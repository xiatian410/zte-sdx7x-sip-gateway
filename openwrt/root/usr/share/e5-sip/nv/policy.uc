// SPDX-License-Identifier: GPL-3.0-only
export const targets = {
    'nv:5280': '0000000000000000',
    '/nv/item_files/modem/mmode/sms_only': '00',
    '/nv/item_files/modem/mmode/ue_usage_setting': '00',
    '/nv/item_files/modem/mmode/voice_domain_pref': '03',
    '/nv/item_files/modem/mmode/nr5g_full_voice_support': '01',
    '/nv/item_files/ims/IMS_enable': '01',
};
export function same(a,b) { return a?.present == b?.present && a?.value == b?.value; };
export function value_ok(id,v) {
    if (targets[id] == null || type(v?.present) != 'bool' || type(v?.value) != 'string') return false;
    if (!v.present) return id != 'nv:5280' && v.value == '';
    return length(v.value) == length(targets[id]) && !match(v.value,/[^0-9a-f]/);
};
export function current_ok(id,v) {
    if (id=='nv:5280' || !v?.present) return value_ok(id,v);
    return targets[id]!=null && type(v?.present)=='bool' && type(v?.value)=='string' && length(v.value)<=128 && length(v.value)%2==0 && !match(v.value,/[^0-9a-f]/);
};
export function validate(j) {
    if (j?.version != 1 || type(j?.device_id) != 'string' || !length(j.device_id) || type(j?.entries) != 'array' || length(j.entries)>6) return false;
    let seen = {};
    for (let e in j.entries) {
        if (seen[e.id] || !value_ok(e.id,e.before) || !value_ok(e.id,e.applied) || !e.applied.present || e.applied.value != targets[e.id] || same(e.before,e.applied)) return false;
        seen[e.id] = true;
    }
    return true;
};
export function capture(items) {
    let entries = [];
    for (let id,want in targets) {
        if (!value_ok(id,items[id])) die('invalid native NV value\n');
        let next = {present:true,value:want};
        if (!same(items[id],next)) push(entries,{id,before:items[id],applied:next});
    }
    return entries;
};
export function restore(j,items,force) {
    if (!validate(j)) die('invalid owned NV journal\n');
    let writes = [], conflicts = [];
    for (let e in j.entries) {
        let current = items[e.id];
        if (!current_ok(e.id,current)) die('invalid native NV value\n');
        if (same(current,e.before)) continue;
        if (!same(current,e.applied)) push(conflicts,{id:e.id,original:e.before,plugin:e.applied,current});
        if (same(current,e.applied) || force) push(writes,{id:e.id,expected:current,next:e.before});
    }
    return {writes,conflicts};
};
