'use strict';
import * as fs from 'fs';
import * as p from '../openwrt/root/usr/share/e5-sip/nv/policy.uc';
const path = getenv('SIP_NV_ROOT')+'/db.json';
let db = json(fs.readfile(path)), req = json(fs.stdin.read('all'));
let out = {ok:true,device_id:db.device_id,items:db.items};
if (req.action == 'apply') {
    for (let w in req.writes) if (!p.value_ok(w.id,w.next) || !p.same(db.items[w.id],w.expected)) out = {ok:false,error:'nv_conflict'};
    if (out.ok) {
        let count = 0;
        for (let w in req.writes) {
            db.items[w.id] = w.next; push(db.writes,w.id);
            if (db.fail_after && ++count >= db.fail_after) {out = {ok:false,error:'nv_write_failed'};break;}
        }
    }
} else if (req.action != 'read' && req.action != 'sync') out = {ok:false,error:'invalid_action'};
fs.writefile(path,sprintf('%J',db));
printf('%J\n',out);
