// SPDX-License-Identifier: GPL-3.0-only
// QMI wire protocol, without filesystem, sockets, timers or hardware access.
export function hx(v, n) {
    let s = '';
    for (let i = 0; i < n; i++) { s += sprintf('%02x', v & 255); v = v >> 8; };
    return s;
};
export function num(s, p, n) {
    let v = 0;
    for (let i = n - 1; i >= 0; i--) v = v * 256 + ord(hexdec(substr(s, (p+i)*2, 2)));
    return v;
};
export function texthex(s) {
    let out = '';
    for (let i = 0; i < length(s); i++) out += hx(ord(s, i), 1);
    return out;
};
export function hextext(s) {
    let out = '';
    for (let i = 0; i < length(s)/2; i++) out += chr(num(s, i, 1));
    return out;
};
export function tlv(t, h) { return hx(t, 1) + hx(length(h)/2, 2) + h; };
export function packet(flag, tx, mid, h) { return hx(flag, 1)+hx(tx, 2)+hx(mid, 2)+hx(length(h)/2, 2)+h; };
export function parse(h) {
    if (type(h) != 'string' || length(h) < 14 || length(h) > 8192 || length(h)%2 || match(h, /[^0-9a-f]/)) return null;
    let n = length(h)/2;
    if (num(h, 5, 2) + 7 != n) return null;
    let m = { flag: num(h, 0, 1), tx: num(h, 1, 2), mid: num(h, 3, 2), tlvs: {} };
    for (let p = 7; p < n;) {
        if (p+3 > n) return null;
        let t = num(h,p,1), l = num(h,p+1,2);
        if (p+3+l > n || m.tlvs[t] != null) return null;
        m.tlvs[t] = substr(h,(p+3)*2,l*2); p += 3+l;
    }
    return m;
};
export function result(m, err, extra) {
    return packet(2,m.tx,m.mid,tlv(2,hx(err ? 1 : 0,2)+hx(err,2))+(extra || ''));
};
export function domains(m, maps) {
    if (m.tlvs[1] == null || !length(m.tlvs[1]) || length(m.tlvs[1]) > 128 || (m.tlvs[16] != null && length(m.tlvs[16]) != 8)) return result(m,1);
    let service = hextext(m.tlvs[1]);
    let list = maps[service] || [];
    let offset = m.tlvs[16] == null ? 0 : num(m.tlvs[16],0,4);
    let entries = '';
    for (let i = offset; i < length(list) && i < offset+32; i++) {
        let d = list[i];
        entries += hx(length(d.name),1)+texthex(d.name)+hx(d.instance,4)+hx(d.valid || 0,1)+hx(d.data || 0,4);
    }
    let count = min(max(length(list)-offset,0),32);
    return result(m,0,tlv(16,hx(length(list),2))+tlv(17,hx(1,2))+tlv(18,hx(count,1)+entries));
};
export function read_domains(h) {
    let m = parse(h);
    if (!m || m.flag != 2 || m.mid != 33 || m.tlvs[2] != '00000000' || length(m.tlvs[16]) != 4) return null;
    let out = [], a = m.tlvs[18];
    if (a == null) return num(m.tlvs[16],0,2) == 0 ? out : null;
    let n = num(a,0,1), p = 1;
    for (let i = 0; i < n; i++) {
        let l = num(a,p++,1);
        if (!l || l > 64 || p+l+9 > length(a)/2) return null;
        push(out,{ name:hextext(substr(a,p*2,l*2)), instance:num(a,p+l,4), valid:num(a,p+l+4,1), data:num(a,p+l+5,4) });
        p += l+9;
    }
    return p == length(a)/2 && n == num(m.tlvs[16],0,2) ? out : null;
};
export function notification(tx, path, state) {
    return packet(4,0,34,tlv(1,hx(state,4))+tlv(2,texthex(path))+tlv(3,hx(tx,2)));
};

// Reuse confirmations only while their exact native descriptors remain open.
export function resume(saved,epoch) {
    let state = json(sprintf('%J',saved));
    let continuous = epoch && state.epoch == epoch;
    if (!continuous) for (let k,l in state.listeners) { l.verified = false; l.pending = {}; }
    state.audio = !!continuous && !!state.audio;
    return state;
};
