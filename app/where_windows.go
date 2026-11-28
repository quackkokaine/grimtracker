//go:build windows

package main

// Live location: read where the player is straight from the running game.
//
// Read-only. GrimTracker opens Grim Dawn with PROCESS_VM_READ and reads a handful of values; it
// never writes to the game, injects code or touches its files. The addresses come from symbols
// that Game.dll and Engine.dll export by name, and the field offsets are decoded from the tiny
// getter functions behind those symbols, so a game patch that moves fields is picked up
// automatically as long as the getters keep their shape.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procReadProcessMemory    = kernel32.NewProc("ReadProcessMemory")
	procModule32FirstW       = kernel32.NewProc("Module32FirstW")
	procModule32NextW        = kernel32.NewProc("Module32NextW")
	procQueryFullProcessName = kernel32.NewProc("QueryFullProcessImageNameW")
)

const (
	th32SnapProcess  = 0x2
	th32SnapModule   = 0x8
	th32SnapModule32 = 0x10
	processVMRead    = 0x0010
	processQueryLtd  = 0x1000
)

type moduleEntry32 struct {
	Size         uint32
	ModuleID     uint32
	ProcessID    uint32
	GlblcntUsage uint32
	ProccntUsage uint32
	ModBaseAddr  uintptr
	ModBaseSize  uint32
	HModule      syscall.Handle
	ModuleName   [256]uint16
	ExePath      [260]uint16
}

// what we learned about this build of the game
type gdLayout struct {
	gameEngine   uint64 // address of GAME::gGameEngine (a pointer)
	objMgrPtr    uint64 // address of the ObjectManager singleton pointer
	playerMgrOff uint32 // GameEngine -> object that knows the main player's id
	playerVSlot  uint32 // ... its virtual getter
	playerIDOff  uint32 // ... id field in what that returns
	mapEnd       uint32 // ObjectManager: id -> object hash map (list end, buckets, mask)
	mapBuckets   uint32
	mapMask      uint32
	coordsOff    uint32 // Entity: WorldCoords (Region*, then x, y, z)
	parentOff    uint32 // Entity: parent entity (when riding/attached)
	nameOff      uint32 // Region: name string
}

var dbg []string

func dbgf(f string, a ...any) {
	if len(dbg) < 60 {
		dbg = append(dbg, fmt.Sprintf(f, a...))
	}
}

type gdProc struct {
	pid    uint32
	h      syscall.Handle
	game   uint64 // Game.dll base
	engine uint64
	lay    gdLayout
}

var (
	whereMu  sync.Mutex
	whereP   *gdProc
	whereErr string
)

type Where struct {
	OK     bool       `json:"ok"`
	Region string     `json:"region,omitempty"`
	Pos    [3]float32 `json:"pos"`
	Error  string     `json:"error,omitempty"`
	Detail string     `json:"detail,omitempty"`
}

func whereDebug() any {
	whereMu.Lock()
	dbg = []string{}
	whereMu.Unlock()
	w := whereNow()
	whereMu.Lock()
	defer whereMu.Unlock()
	lay := gdLayout{}
	if whereP != nil {
		lay = whereP.lay
	}
	return map[string]any{"where": w, "trail": dbg, "layout": fmt.Sprintf("%+v", lay)}
}

func whereNow() Where {
	whereMu.Lock()
	defer whereMu.Unlock()
	if whereP != nil {
		if w, err := whereP.read(); err == nil {
			return w
		} else {
			// game closed, or a loading screen: drop the handle and try again next time
			syscall.CloseHandle(whereP.h)
			whereP = nil
			if !strings.Contains(err.Error(), "not running") {
				whereErr = err.Error()
			}
		}
	}
	p, err := attachGD()
	if err != nil {
		return Where{Error: err.Error(), Detail: whereErr}
	}
	whereP = p
	w, err := p.read()
	if err != nil {
		return Where{Error: err.Error()}
	}
	return w
}

func attachGD() (*gdProc, error) {
	snap, err := syscall.CreateToolhelp32Snapshot(th32SnapProcess, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(snap)
	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	var pid uint32
	for e := syscall.Process32First(snap, &pe); e == nil; e = syscall.Process32Next(snap, &pe) {
		if strings.EqualFold(syscall.UTF16ToString(pe.ExeFile[:]), "Grim Dawn.exe") {
			pid = pe.ProcessID
			break
		}
	}
	if pid == 0 {
		return nil, errors.New("Grim Dawn is not running")
	}
	h, err := syscall.OpenProcess(processVMRead|processQueryLtd, false, pid)
	if err != nil {
		return nil, fmt.Errorf("couldn't open Grim Dawn: %v", err)
	}
	p := &gdProc{pid: pid, h: h}
	mods := map[string]string{}
	ms, err := syscall.CreateToolhelp32Snapshot(th32SnapModule|th32SnapModule32, pid)
	if err == nil {
		var me moduleEntry32
		me.Size = uint32(unsafe.Sizeof(me))
		r, _, _ := procModule32FirstW.Call(uintptr(ms), uintptr(unsafe.Pointer(&me)))
		for r != 0 {
			name := strings.ToLower(syscall.UTF16ToString(me.ModuleName[:]))
			switch name {
			case "game.dll":
				p.game = uint64(me.ModBaseAddr)
				mods["game"] = syscall.UTF16ToString(me.ExePath[:])
			case "engine.dll":
				p.engine = uint64(me.ModBaseAddr)
				mods["engine"] = syscall.UTF16ToString(me.ExePath[:])
			}
			r, _, _ = procModule32NextW.Call(uintptr(ms), uintptr(unsafe.Pointer(&me)))
		}
		syscall.CloseHandle(ms)
	}
	if p.game == 0 || p.engine == 0 {
		syscall.CloseHandle(h)
		return nil, errors.New("Grim Dawn is still starting")
	}
	lay, err := learnLayout(mods["game"], mods["engine"], p.game, p.engine)
	if err != nil {
		syscall.CloseHandle(h)
		return nil, err
	}
	p.lay = lay
	logger.Printf("live location: attached to Grim Dawn (pid %d), layout %+v", pid, lay)
	return p, nil
}

func (p *gdProc) mem(addr uint64, n int) ([]byte, error) {
	if addr < 0x10000 {
		return nil, errors.New("bad pointer")
	}
	b := make([]byte, n)
	var got uintptr
	r, _, e := procReadProcessMemory.Call(uintptr(p.h), uintptr(addr), uintptr(unsafe.Pointer(&b[0])), uintptr(n), uintptr(unsafe.Pointer(&got)))
	if r == 0 || int(got) != n {
		if e == syscall.Errno(299) || e == syscall.Errno(998) { // partial copy / invalid access
			return nil, errors.New("pointer not readable")
		}
		if code, _ := e.(syscall.Errno); code == 5 || code == 6 { // access denied / handle gone
			return nil, errors.New("Grim Dawn is not running")
		}
		return nil, fmt.Errorf("read failed: %v", e)
	}
	return b, nil
}
func (p *gdProc) u64(a uint64) (uint64, error) {
	b, err := p.mem(a, 8)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b), nil
}
func (p *gdProc) u32(a uint64) (uint32, error) {
	b, err := p.mem(a, 4)
	if err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b), nil
}

// MSVC std::string: 16-byte inline buffer or a pointer, then size, then capacity
func (p *gdProc) str(a uint64) (string, error) {
	b, err := p.mem(a, 32)
	if err != nil {
		return "", err
	}
	size := binary.LittleEndian.Uint64(b[16:])
	cap_ := binary.LittleEndian.Uint64(b[24:])
	if size > 1024 {
		return "", errors.New("bad string")
	}
	if cap_ < 16 {
		return string(b[:size]), nil
	}
	s, err := p.mem(binary.LittleEndian.Uint64(b), int(size))
	return string(s), err
}

func (p *gdProc) read() (Where, error) {
	L := p.lay
	ge, err := p.u64(L.gameEngine)
	if err != nil {
		return Where{}, err
	}
	if ge == 0 {
		return Where{Error: "at the main menu"}, nil
	}
	dbgf("gameEngine=%x", ge)
	pm, err := p.u64(ge + uint64(L.playerMgrOff))
	dbgf("playerMgr=%x err=%v", pm, err)
	if err != nil || pm == 0 {
		return Where{Error: "no character loaded"}, nil
	}
	// call pm->vfunc(): decode the getter's code instead of running it
	vt, err := p.u64(pm)
	if err != nil {
		return Where{}, err
	}
	fn, err := p.u64(vt + uint64(L.playerVSlot))
	if err != nil {
		return Where{}, err
	}
	code, err := p.mem(fn, 16)
	if err != nil {
		return Where{}, err
	}
	dbgf("vtable=%x fn=%x code=% x", vt, fn, code)
	x, err := emulateGetter(p, code, pm)
	dbgf("getter result=%x err=%v", x, err)
	if err != nil {
		return Where{Error: "unknown game build", Detail: err.Error()}, nil
	}
	id, err := p.u32(x + uint64(L.playerIDOff))
	if raw, e2 := p.mem(x, 48); e2 == nil {
		dbgf("result bytes=% x", raw)
	}
	dbgf("id=%d err=%v", id, err)
	if err != nil || id == 0 {
		return Where{Error: "no character loaded"}, nil
	}
	player, err := p.lookup(id)
	dbgf("player=%x err=%v", player, err)
	if err != nil || player == 0 {
		return Where{Error: "no character loaded"}, nil
	}
	// a character riding something has a parent entity: its coordinates are the parent's
	e := player
	for i := 0; i < 8; i++ {
		par, err := p.u64(e + uint64(L.parentOff))
		if err != nil || par == 0 {
			break
		}
		e = par
	}
	wc, err := p.mem(e+uint64(L.coordsOff), 20)
	if err != nil {
		return Where{}, err
	}
	region := binary.LittleEndian.Uint64(wc)
	if region == 0 {
		return Where{Error: "loading"}, nil
	}
	name, err := p.str(region + uint64(L.nameOff))
	if err != nil {
		return Where{}, err
	}
	w := Where{OK: true, Region: name}
	for i := 0; i < 3; i++ {
		w.Pos[i] = math.Float32frombits(binary.LittleEndian.Uint32(wc[8+4*i:]))
	}
	return w, nil
}

// ObjectManager keeps objects in a std::unordered_map<uint32, Object*> (FNV-1a hashed ids)
func (p *gdProc) lookup(id uint32) (uint64, error) {
	L := p.lay
	om, err := p.u64(p.lay.objMgrPtr)
	if err != nil || om == 0 {
		return 0, errors.New("no object manager")
	}
	end, err := p.u64(om + uint64(L.mapEnd))
	if err != nil {
		return 0, err
	}
	vec, err := p.u64(om + uint64(L.mapBuckets))
	if err != nil {
		return 0, err
	}
	mask, err := p.u64(om + uint64(L.mapMask))
	if err != nil {
		return 0, err
	}
	h := uint64(0xcbf29ce484222325)
	for i := 0; i < 4; i++ {
		h ^= uint64(byte(id >> (8 * i)))
		h *= 0x100000001b3
	}
	b := h & mask
	dbgf("om=%x end=%x vec=%x mask=%x bucket=%d", om, end, vec, mask, b)
	pair, err := p.mem(vec+16*b, 16)
	if err != nil {
		return 0, err
	}
	lo, hi := binary.LittleEndian.Uint64(pair), binary.LittleEndian.Uint64(pair[8:])
	if lo == end {
		return 0, errors.New("not found")
	}
	stop, err := p.u64(hi) // hi->next
	if err != nil {
		return 0, err
	}
	for n, i := lo, 0; n != stop && n != end && i < 4096; i++ {
		node, err := p.mem(n, 32)
		if err != nil {
			return 0, err
		}
		dbgf("node %x key=%d val=%x", n, binary.LittleEndian.Uint32(node[16:]), binary.LittleEndian.Uint64(node[24:]))
		if binary.LittleEndian.Uint32(node[16:]) == id {
			return binary.LittleEndian.Uint64(node[24:]), nil
		}
		n = binary.LittleEndian.Uint64(node)
	}
	return 0, errors.New("not found")
}

// The few getter shapes MSVC emits: lea/mov rax,[rcx+disp]; ret
func emulateGetter(p *gdProc, c []byte, this uint64) (uint64, error) {
	switch {
	case len(c) >= 8 && c[0] == 0x48 && c[1] == 0x8D && c[2] == 0x81 && c[7] == 0xC3:
		return this + uint64(binary.LittleEndian.Uint32(c[3:])), nil
	case len(c) >= 5 && c[0] == 0x48 && c[1] == 0x8D && c[2] == 0x41 && c[4] == 0xC3:
		return this + uint64(c[3]), nil
	case len(c) >= 8 && c[0] == 0x48 && c[1] == 0x8B && c[2] == 0x81 && c[7] == 0xC3:
		return p.u64(this + uint64(binary.LittleEndian.Uint32(c[3:])))
	case len(c) >= 5 && c[0] == 0x48 && c[1] == 0x8B && c[2] == 0x41 && c[4] == 0xC3:
		return p.u64(this + uint64(c[3]))
	case len(c) >= 4 && c[0] == 0x48 && c[1] == 0x8B && c[2] == 0x01 && c[3] == 0xC3:
		return p.u64(this)
	case len(c) >= 4 && c[0] == 0x48 && c[1] == 0x8B && c[2] == 0xC1 && c[3] == 0xC3:
		return this, nil
	}
	return 0, fmt.Errorf("getter % x", c[:12])
}

/* ---------- learning this build's layout from the DLLs on disk ---------- */

type peFile struct {
	d    []byte
	secs [][4]uint32 // va, vsize, rawptr, rawsize
	exp  map[string]uint32
}

func openPE(path string) (*peFile, error) {
	d, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(d) < 0x400 {
		return nil, errors.New("not a PE file")
	}
	pe := binary.LittleEndian.Uint32(d[0x3c:])
	nsec := int(binary.LittleEndian.Uint16(d[pe+6:]))
	opt := uint32(binary.LittleEndian.Uint16(d[pe+20:]))
	f := &peFile{d: d, exp: map[string]uint32{}}
	for i := 0; i < nsec; i++ {
		so := pe + 24 + opt + uint32(40*i)
		f.secs = append(f.secs, [4]uint32{binary.LittleEndian.Uint32(d[so+12:]), binary.LittleEndian.Uint32(d[so+8:]), binary.LittleEndian.Uint32(d[so+20:]), binary.LittleEndian.Uint32(d[so+16:])})
	}
	er := binary.LittleEndian.Uint32(d[pe+24+112:])
	eo := f.off(er)
	if eo == 0 {
		return nil, errors.New("no exports")
	}
	nnames := binary.LittleEndian.Uint32(d[eo+24:])
	afun, anames, aords := binary.LittleEndian.Uint32(d[eo+28:]), binary.LittleEndian.Uint32(d[eo+32:]), binary.LittleEndian.Uint32(d[eo+36:])
	for i := uint32(0); i < nnames; i++ {
		no := f.off(binary.LittleEndian.Uint32(d[f.off(anames)+4*i:]))
		end := no
		for end < uint32(len(d)) && d[end] != 0 {
			end++
		}
		ord := binary.LittleEndian.Uint16(d[f.off(aords)+2*i:])
		f.exp[string(d[no:end])] = binary.LittleEndian.Uint32(d[f.off(afun)+4*uint32(ord):])
	}
	return f, nil
}

func (f *peFile) off(rva uint32) uint32 {
	for _, s := range f.secs {
		sz := s[1]
		if s[3] > sz {
			sz = s[3]
		}
		if rva >= s[0] && rva < s[0]+sz {
			return s[2] + rva - s[0]
		}
	}
	return 0
}

func (f *peFile) code(name string, n int) (uint32, []byte, error) {
	rva, ok := f.exp[name]
	if !ok {
		return 0, nil, fmt.Errorf("symbol not found: %s", name)
	}
	o := f.off(rva)
	if o == 0 || int(o)+n > len(f.d) {
		return 0, nil, fmt.Errorf("bad symbol: %s", name)
	}
	return rva, f.d[o : int(o)+n], nil
}

// find a byte pattern (0xFFFF = any byte) and return where it starts
func find(c []byte, pat []int) int {
outer:
	for i := 0; i+len(pat) <= len(c); i++ {
		for j, v := range pat {
			if v >= 0 && c[i+j] != byte(v) {
				continue outer
			}
		}
		return i
	}
	return -1
}

func le32(c []byte, i int) uint32 { return binary.LittleEndian.Uint32(c[i:]) }

func learnLayout(gamePath, enginePath string, gameBase, engineBase uint64) (gdLayout, error) {
	var L gdLayout
	if gamePath == "" || enginePath == "" {
		return L, errors.New("couldn't find the game's files")
	}
	G, err := openPE(gamePath)
	if err != nil {
		return L, err
	}
	E, err := openPE(enginePath)
	if err != nil {
		return L, err
	}
	bad := func(what string) (gdLayout, error) {
		return L, fmt.Errorf("this Grim Dawn version isn't supported yet (%s)", what)
	}
	rva, ok := G.exp["?gGameEngine@GAME@@3PEAVGameEngine@1@EA"]
	if !ok {
		return bad("gGameEngine")
	}
	L.gameEngine = gameBase + uint64(rva)

	// ObjectManager singleton: mov rbx,[rip+disp] inside Singleton<ObjectManager>::Get
	// (the first static is the singleton's lock; the instance is what it returns: mov rax,[rip+disp]; test rax,rax)
	srva, sc, err := E.code("?Get@?$Singleton@VObjectManager@GAME@@@GAME@@SAPEAVObjectManager@2@XZ", 0xA0)
	if err != nil {
		return bad("object manager")
	}
	if i := find(sc, []int{0x48, 0x8B, 0x05, -1, -1, -1, -1, 0x48, 0x85, 0xC0}); i >= 0 {
		L.objMgrPtr = engineBase + uint64(srva) + uint64(i+7) + uint64(int64(int32(le32(sc, i+3))))
	} else {
		return bad("object manager pointer")
	}

	// GameEngine::GetMainPlayer: mov rcx,[rcx+off]; mov rax,[rcx]; call [rax+slot]; cmp dword [rax+idoff],0 ... call lookup
	mrva, mc, err := G.code("?GetMainPlayer@GameEngine@GAME@@QEBAPEAVPlayer@2@XZ", 96)
	if err != nil {
		return bad("main player")
	}
	if i := find(mc, []int{0x48, 0x8B, 0x89}); i >= 0 {
		L.playerMgrOff = le32(mc, i+3)
	} else {
		return bad("player manager")
	}
	if i := find(mc, []int{0xFF, 0x50}); i >= 0 {
		L.playerVSlot = uint32(mc[i+2])
	} else {
		return bad("player getter")
	}
	if i := find(mc, []int{0x83, 0x78, -1, 0x00}); i >= 0 {
		L.playerIDOff = uint32(mc[i+2])
	} else {
		return bad("player id")
	}
	// the lookup is the call after the ObjectManager singleton call: e8 rel32
	look := -1
	if s := find(mc, []int{0xFF, 0x15}); s >= 0 {
		for i := s + 6; i+5 <= len(mc); i++ {
			if mc[i] == 0xE8 {
				look = i
				break
			}
		}
	}
	if look < 0 {
		return bad("object lookup")
	}
	lrva := mrva + uint32(look+5) + le32(mc, look+1)
	lo := G.off(lrva)
	if lo == 0 {
		return bad("object lookup address")
	}
	lc := G.d[lo : lo+0xC0]
	// mov rdx,[rsi+buckets]; mov rcx,[rsi+mask]; mov r8,[rsi+end]
	if i := find(lc, []int{0x48, 0x8B, 0x56}); i >= 0 {
		L.mapBuckets = uint32(lc[i+3])
	}
	if i := find(lc, []int{0x48, 0x8B, 0x4E}); i >= 0 {
		L.mapMask = uint32(lc[i+3])
	}
	if i := find(lc, []int{0x4C, 0x8B, 0x46}); i >= 0 {
		L.mapEnd = uint32(lc[i+3])
	}
	if L.mapBuckets == 0 || L.mapMask == 0 || L.mapEnd == 0 || find(lc, []int{0x48, 0xB8, 0x25, 0x23, 0x22, 0x84}) < 0 {
		return bad("object map")
	}

	// Entity::GetCoordsUnparented: lea rax,[rcx+coords]
	_, cc, err := E.code("?GetCoordsUnparented@Entity@GAME@@QEBAAEBVWorldCoords@2@XZ", 8)
	if err != nil || cc[0] != 0x48 || cc[1] != 0x8D || cc[2] != 0x81 {
		return bad("coordinates")
	}
	L.coordsOff = le32(cc, 3)
	// Entity::GetRegion: mov rax,[rcx+parent] ... mov rax,[rcx+coords]
	_, rc, err := E.code("?GetRegion@Entity@GAME@@QEBAPEAVRegion@2@XZ", 40)
	if err != nil || rc[0] != 0x48 || rc[1] != 0x8B || rc[2] != 0x81 {
		return bad("region")
	}
	L.parentOff = le32(rc, 3)
	// Region::GetName: lea rax,[rcx+name]
	_, nc, err := E.code("?GetName@Region@GAME@@QEBAAEBV?$basic_string@DU?$char_traits@D@std@@V?$allocator@D@2@@std@@XZ", 8)
	if err != nil || nc[0] != 0x48 || nc[1] != 0x8D {
		return bad("region name")
	}
	switch nc[2] {
	case 0x41:
		L.nameOff = uint32(nc[3])
	case 0x81:
		L.nameOff = le32(nc, 3)
	default:
		return bad("region name offset")
	}
	return L, nil
}
