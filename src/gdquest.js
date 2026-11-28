/* ===== Grim Dawn quests =====
   - parseQst: a quest definition (.qst inside resources/Quests.arc, QST2 format).
     Gives quest uid, task uids, English names and the rewards / tokens each task hands out.
   - parseProgress: a character's quests.gdd (QSTX) for one difficulty: story tokens and the
     state of every task of every quest.
   Layouts follow gd-edit (github.com/Odie/gd-edit), with the newer task-state layout
   (block version 4) worked out from real saves. Read only. */
const GDQuest = (() => {
  // ---------- quest definitions ----------
  function parseQst(u8) {
    const dv = new DataView(u8.buffer, u8.byteOffset, u8.byteLength);
    let p = 0;
    const int = () => { const v = dv.getInt32(p, true); p += 4; return v; };
    const uint = () => { const v = dv.getUint32(p, true); p += 4; return v; };
    const byte = () => u8[p++];
    const flt = () => { const v = dv.getFloat32(p, true); p += 4; return v; };
    const dec = new TextDecoder("utf-8");
    const str = () => { const n = int(); if (n < 0 || n > 1 << 20 || p + n > u8.length) throw new Error("bad string"); const s = dec.decode(u8.subarray(p, p + n)); p += n; return s; };
    const arr = f => { const n = int(); if (n < 0 || n > 100000) throw new Error("bad count"); const a = []; for (let i = 0; i < n; i++) a.push(f()); return a; };
    if (uint() !== 0x32545351) throw new Error("not a QST2 file"); int(); // magic, version
    int(); // block length
    const luaArgs = () => arr(() => { int(); byte(); flt(); str(); });
    const COND = [
      () => (str(), byte()), () => (str(), int(), byte()), () => int(), () => int(), () => int(), () => byte(),
      () => (str(), int()), () => (str(), byte()), () => int(), () => (str(), int(), byte()), () => (arr(str), int()),
      () => (str(), int(), int(), byte()), () => (str(), luaArgs()), () => byte(), () => (str(), int(), byte()),
      () => (str(), int()), () => (arr(str), int()), () => 0, () => (str(), byte()), () => (str(), byte()),
      () => (str(), byte()), () => (str(), int()), () => int(), () => int(), () => int(), () => (int(), byte())];
    const conditions = () => { const n = int(); if (!n) return; int(); for (let i = 0; i < n; i++) { const t = int(); const f = COND[t]; if (!f) throw new Error("condition type " + t); byte(); int(); f(); } };
    // actions: keep the ones a tracker cares about
    const action = out => {
      const t = int(); byte();
      switch (t) {
        case 1: str(); int(); break;                       // begin task
        case 2: str(); break;                              // complete quest
        case 3: str(); int(); break;                       // complete task
        case 4: out.iron = (out.iron || 0) + int(); break; // money
        case 5: str(); int(); break;                       // faction
        case 6: { const d = str(); const n = int(); (out.items = out.items || []).push(d); void n; break; }
        case 7: int(); break;
        case 8: out.xp = (out.xp || 0) + int(); break;
        case 9: (out.tokens = out.tokens || []).push(str()); break;
        case 10: str(); break;
        case 11: str(); luaArgs(); break;
        case 12: case 13: str(); break;
        case 14: int(); break;
        case 15: out.skill = (out.skill || 0) + int(); break;
        case 16: break;
        case 17: str(); break;
        case 18: out.attr = (out.attr || 0) + int(); break;
        case 19: str(); break;
        case 20: { const d = str(); int(); (out.items = out.items || []).push(d); break; }
        case 21: str(); int(); int(); break;
        case 22: case 23: str(); break;
        case 24: str(); int(); break;
        case 25: out.devotion = (out.devotion || 0) + int(); break;
        case 26: out.tribute = (out.tribute || 0) + int(); break;
        case 27: int(); break;
        case 28: str(); byte(); break;
        default: throw new Error("action type " + t);
      }
    };
    const event = rw => { int(); conditions(); arr(() => action(rw)); return 1; };
    const quest = { uid: uint(), flags: int(), tasks: [] };
    const nt = int();
    for (let i = 0; i < nt; i++) {
      const task = { uid: uint(), flags: int(), reward: {} };
      task.nAccept = arr(() => event(task.reward)).length;            // on accept
      task.objectives = arr(() => { const o = { uid: uint() }; int(); conditions(); arr(() => action(task.reward)); return o; });
      task.nComplete = arr(() => event(task.reward)).length;          // on complete
      task.blocker = !!byte(); byte();
      quest.tasks.push(task);
    }
    // string tables: per locale, [quest name, (task name, task description)..., objective/event lines...]
    const tables = arr(() => ({ name: str(), tags: arr(str) }));
    const en = tables.find(t => t.name === "enUS") || tables[0];
    if (en) {
      // [area, quest name, then per task: name, description, one line per accept event,
      //  one per objective, one per complete event]
      const tags = en.tags; let k = 0;
      quest.area = tags[k++] || ""; quest.name = tags[k++] || "";
      for (const t of quest.tasks) {
        t.name = tags[k++] || ""; t.desc = tags[k++] || ""; k += t.nAccept;
        for (const o of t.objectives) o.text = tags[k++] || "";
        k += t.nComplete;
      }
      quest.tagsOk = k === tags.length;
    }
    return quest;
  }

  // ---------- quests.gdd ----------
  function Reader(buf) {
    const dv = new DataView(buf.buffer || buf, buf.byteOffset || 0, buf.byteLength);
    const len = dv.byteLength; let pos = 0, key = 0; const table = new Uint32Array(256);
    const upd = b => { key = (key ^ table[b]) >>> 0; };
    const need = n => { if (pos + n > len) throw new Error("unexpected end of quest file"); };
    return {
      get pos() { return pos; },
      init() { let k = (dv.getUint32(0, true) ^ 0x55555555) >>> 0; key = k; pos = 4; for (let i = 0; i < 256; i++) { k = ((k >>> 1) | (k << 31)) >>> 0; k = Math.imul(k, 39916801) >>> 0; table[i] = k; } },
      int() { need(4); const r = (dv.getUint32(pos, true) ^ key) >>> 0; for (let i = 0; i < 4; i++) upd(dv.getUint8(pos + i)); pos += 4; return r; },
      byte() { need(1); const raw = dv.getUint8(pos); const r = (raw ^ key) & 255; upd(raw); pos++; return r; },
      next() { need(4); const r = (dv.getUint32(pos, true) ^ key) >>> 0; pos += 4; return r; },
      skip(n) { need(n); for (let i = 0; i < n; i++) upd(dv.getUint8(pos++)); },
      str() { const n = this.int(); if (n > 4096) throw new Error("bad token"); let s = ""; for (let i = 0; i < n; i++) s += String.fromCharCode(this.byte()); return s; },
      get len() { return len; },
    };
  }
  function parseProgress(buf) {
    const r = Reader(buf); r.init();
    if (r.int() !== 0x58545351) throw new Error("not a quest progress file");
    r.int(); r.skip(16);
    const out = { tokens: [], quests: [] };
    while (r.pos < r.len) {
      const id = r.int(), blen = r.next(), end = r.pos + blen;
      const ver = r.int();
      if (id === 10) { const n = r.int(); for (let i = 0; i < n; i++) out.tokens.push(r.str()); }
      else if (id === 11) {
        const n = r.int();
        for (let i = 0; i < n; i++) {
          const q = { uid: r.int(), tasks: [] }; r.skip(16); r.int(); const ql = r.next(), qe = r.pos + ql;
          const nt = r.int();
          for (let j = 0; j < nt; j++) {
            const uid = r.int(); r.skip(16); r.int(); const tl = r.next(), te = r.pos + tl;
            const state = r.int(), inProgress = r.byte();
            const objs = []; const no = ver >= 4 ? (tl - 6) >> 2 : (tl - 5) >> 2;
            for (let k = 0; k < no; k++) objs.push(r.int());
            if (r.pos < te) r.skip(te - r.pos);
            r.next();
            q.tasks.push({ uid, state, inProgress, objs });
          }
          if (r.pos < qe) r.skip(qe - r.pos);
          r.next(); out.quests.push(q);
        }
      } else r.skip(end - r.pos);
      if (r.pos !== end) r.skip(Math.max(0, end - r.pos));
      r.next();
    }
    return out;
  }
  return { parseQst, parseProgress };
})();
if (typeof module !== "undefined") module.exports = GDQuest;
