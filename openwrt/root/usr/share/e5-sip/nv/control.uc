// SPDX-License-Identifier: GPL-3.0-only
// Own only individual NV/EFS changes. No whole-NV restore or efs-clear operation.
'use strict';
import * as fs from 'fs';
import * as policy from './policy.uc';

const ROOT = getenv('SIP_NV_ROOT') || '';
const DIR = ROOT+'/etc/e5-sip';
const RUN = ROOT+'/run/e5-sip';
const FILE = DIR+'/nv-journal.json';
const LOCK = RUN+'/nv-controller.lock';
const IO = getenv('SIP_NV_IO') || '/usr/sbin/e5-sip-gateway voice-nv-io';
let locked = false, was_running = false, restore_service = true, failure = null;

function saveHelper() {
    let override = getenv('SIP_NV_SAVE');
    if (override) return override;
    // MU5252 firmware ships a tf-modem helper that snapshots the RAM modemst
    // after EFS writes. u60pro firmware has no such helper; the EFS2 sync is
    // the commit and its errors stay explicit.
    if (fs.stat(ROOT+'/usr/sbin/tf-modem')) return ROOT+'/usr/sbin/tf-modem efs-save';
    return '';
}

function reject(result) { failure=result; die((result.error || 'nv_controller_failed')+'\n'); }
function fail(error) { reject({ok:false,error}); }
function quote(s) { return "'"+replace(s,/'/g,"'\\''")+"'"; }
function atomic(name,obj) {
    if (!fs.writefile(name+'.new',sprintf('%J\n',obj)) || !fs.rename(name+'.new',name)) fail('nv_journal_write_failed');
    fs.chmod(name,0600);
}
function journal() {
    let raw = fs.readfile(FILE);
    if (!raw) return null;
    let j = json(raw);
    if (!policy.validate(j)) fail('nv_journal_invalid');
    return j;
}
function summary(j) {
    let boot = fs.readfile(ROOT+'/proc/sys/kernel/random/boot_id');
    let reboot = !!j?.reboot_required && (!boot || !j?.applied_boot_id || boot == j.applied_boot_id);
    return {ok:true,available:true,initialized:!!j,enabled:!!j?.enabled,
        phase:j?.phase || 'uninitialized',changed:length(j?.entries || []),
        reboot_required:reboot,items:map(j?.entries || [],e => e.id)};
}
function lock() {
    fs.mkdir(RUN,0700);
    if (!fs.mkdir(LOCK,0700)) {
        let owner = int(fs.readfile(LOCK+'/owner') || '0');
        let command = owner > 1 ? fs.readfile('/proc/'+owner+'/cmdline') : null;
        if (command && index(command,'/nv/control.uc') >= 0) fail('nv_busy');
        fs.unlink(LOCK+'/request.json'); fs.unlink(LOCK+'/owner');
        if (!fs.rmdir(LOCK) || !fs.mkdir(LOCK,0700)) fail('nv_busy');
    }
    locked = true;
    fs.writefile(LOCK+'/owner',fs.readlink('/proc/self'));
}
function run(command) {
    let p = fs.popen(command,'r');
    if (!p) fail('nv_helper_unavailable');
    let data = p.read('all'), code = p.close();
    if (code) fail('nv_helper_failed');
    return data;
}
function native(request) {
    if (!fs.writefile(LOCK+'/request.json',sprintf('%J',request))) fail('nv_journal_write_failed');
    fs.chmod(LOCK+'/request.json',0600);
    let result = json(run(IO+' < '+quote(LOCK+'/request.json')));
    if (!result?.ok) reject(result || {ok:false,error:'nv_io_unavailable'});
    return result;
}
function quiesce() {
    let voice = json(fs.readfile(RUN+'/sdx7x-voice.json') || '{}');
    if (voice.active || length(voice.calls || [])) fail('nv_call_busy');
    was_running = !!fs.stat(RUN+'/admin.sock');
    if (was_running && !ROOT) run('/etc/init.d/e5-sip-gateway stop');
}
function persist(j) {
    // Save the current live EFS after scoped writes; never load an old modemst
    // image or discard unrelated current changes. Sync errors remain explicit.
    native({action:'sync'});
    let helper = saveHelper();
    if (helper) run(helper);
    j.reboot_required = true;
    j.applied_boot_id = fs.readfile(ROOT+'/proc/sys/kernel/random/boot_id') || '';
}
function archive(j) {
    fs.mkdir(DIR+'/nv-history',0700);
    let path = DIR+'/nv-history/'+j.generation+'.json';
    if (fs.stat(path)) fail('nv_backup_exists');
    atomic(path,j);
}
function preflight(j,current,request) {
    let plan = policy.restore(j,current.items,false);
    if (!length(plan.conflicts)) return plan;
    let approved = !!request.force && request.confirmation && request.confirmation == j.confirmation?.token;
    if (approved) {
        for (let e in plan.conflicts) if (!policy.same(j.confirmation.observed[e.id],e.current)) approved = false;
        // Approval is scoped to exactly the items in the displayed preview.
        if (length(keys(j.confirmation.observed)) != length(plan.conflicts)) approved = false;
    }
    if (approved) return policy.restore(j,current.items,true);
    let token = sprintf('%d-%s',time(),fs.readlink('/proc/self'));
    let observed = {};
    for (let e in plan.conflicts) observed[e.id] = e.current;
    j.confirmation = {token,observed}; atomic(FILE,j);
    reject({ok:false,error:'nv_conflict',conflicts:plan.conflicts,confirmation:token});
}
function change(enabled,request,uninstall) {
    let j = journal();
    if (!enabled && !j) return summary(null);
    // A completed restore releases ownership. Later external changes are not ours.
    if (!enabled && j && !j.enabled && j.phase == 'restored') return summary(j);
    if (enabled && j?.enabled && j.phase == 'enabled') return summary(j);
    if (enabled && j && j.phase != 'restored') fail('nv_restore_pending');
    quiesce();
    let current = native({action:'read'});
    if (j && current.device_id != j.device_id) fail('nv_backup_device_mismatch');
    let writes, needs_persist = j && (j.phase == 'applying' || j.phase == 'restoring');
    if (enabled) {
        j = {version:1,device_id:current.device_id,generation:sprintf('%d-%s',time(),fs.readlink('/proc/self')),
             enabled:false,phase:'applying',entries:policy.capture(current.items),reboot_required:false};
        archive(j);
        writes = map(j.entries,e => ({id:e.id,expected:e.before,next:e.applied}));
    } else {
        let plan = preflight(j,current,request);
        writes = plan.writes;
        j.phase = 'restoring'; j.enabled = false;
    }
    // Persist before the first modem write, so a crash can be resumed or restored
    // using precisely this transaction's items and original values.
    delete j.confirmation;
    atomic(FILE,j);
    if (length(writes)) native({action:'apply',writes});
    // Even an interrupted previous attempt may need its successful writes saved.
    if (length(writes) || needs_persist) persist(j);
    j.enabled = enabled; j.phase = enabled ? 'enabled' : 'restored';
    atomic(FILE,j);
    if (uninstall) restore_service = false;
    return summary(j);
}

let answer;
try {
    let compatible = fs.readfile(ROOT+'/proc/device-tree/compatible') || '';
    let boards = split(compatible,'\x00');
    if (index(boards,'zte,mu5252') < 0 && index(boards,'zte,mu5250') < 0) {
        answer = {ok:true,available:false,enabled:false};
    } else {
        fs.mkdir(DIR,0700);
        let action = ARGV[0] || 'status';
        if (action == 'status') answer = summary(journal());
        else {
            let request = json(fs.stdin.read('all') || '{}');
            if (type(request) != 'object') fail('invalid_request');
            for (let key in keys(request)) if (index(['enabled','force','confirmation'],key)<0) fail('invalid_request');
            if (request.force != null && type(request.force) != 'bool') fail('invalid_request');
            if (request.confirmation != null && (type(request.confirmation) != 'string' || length(request.confirmation)>128)) fail('invalid_request');
            lock();
            if (action == 'install') answer = journal() ? summary(journal()) : change(true,request,false);
            else if (action == 'enable') answer = change(true,request,false);
            else if (action == 'disable' || action == 'uninstall') answer = change(false,request,action=='uninstall');
            else if (action == 'set' && type(request.enabled) == 'bool') answer = change(request.enabled,request,false);
            else fail('invalid_request');
        }
    }
} catch (e) {
    answer = failure || {ok:false,error:'nv_controller_failed'};
}
{
    if (locked) { fs.unlink(LOCK+'/request.json'); fs.unlink(LOCK+'/owner'); fs.rmdir(LOCK); }
    if (was_running && restore_service && !ROOT) {
        try { run('/etc/init.d/e5-sip-gateway start'); } catch (e) {
            answer = {ok:false,error:'nv_gateway_restart_failed',nv_result:answer};
        }
    }
}
printf('%J\n',answer);
