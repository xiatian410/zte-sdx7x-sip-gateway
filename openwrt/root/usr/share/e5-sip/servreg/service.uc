// SPDX-License-Identifier: GPL-3.0-only
// TopFlow AP audio service registry. ucode owns policy; the native child only
// transports datagrams. The selected model's native locator is replaced once
// its complete root/oem/GPS profile has been checked, never raced on QRTR.
'use strict';
import * as fs from 'fs';
import * as io from 'io';
import * as loop from 'uloop';
import * as ubus from 'ubus';
import * as q from './protocol.uc';

const RUN = '/run/e5-sip';
const PROFILE = json(fs.readfile('/usr/share/e5-sip/servreg/topflow.json'));
if (PROFILE?.version != 1 || PROFILE?.compatible != 'zte,mu5252' || !length(PROFILE.evidence)) die('missing explicit TopFlow service profile\n');
const DRIVER = '/sys/bus/auxiliary/drivers/qcom_pd_mapper.qcom-pdm-mapper';
const DEVICE = 'qcom_common.pd-mapper.0';
const DOMAIN = 'msm/adsp/audio_pd';
const UP = 0x1fffffff, DOWN = 0x0fffffff, CTRL = 0xfffffffe;
let bound = [], maps = {}, listeners = {}, pending = {}, seq = 0;
let mapped = false, advertised = false, audio = false, peer = null;
let epoch = null;
let input = '', stopping = false, command = null, reader = null;
let startup = null, bus = null;
let modem_node = null, modem_online = false;
let watched = [0,0], dead = [0,0];
let acknowledgements = 0, seen_locator = false, seen_notifier = false, object = null;

function log(s) { warn('sdx7x-servreg: ', s, '\n'); }
function put(name,value) {
    let path = RUN+'/'+name;
    if (!fs.writefile(path+'.new',sprintf('%J',value)) || !fs.rename(path+'.new',path)) die('cannot save registry state\n');
}
function nextid() { seq = seq%65535 + 1; return seq; }
function send(id, node, port, data) {
    let line = sprintf('%d %d %d %s\n', id, node, port, data);
    if (!command || command.write(line) != length(line)) die('relay write failed\n');
}
function control(id, cmd, service, inst) {
    send(id,bound[id].node,CTRL,q.hx(cmd,4)+q.hx(service,4)+q.hx(inst,4)+q.hx(bound[id].node,4)+q.hx(bound[id].port,4));
}
function save() {
    let subscribed = false;
    for (let k, l in listeners) if (l.node == modem_node && l.path == DOMAIN+'/avs/audio' && l.verified) subscribed = true;
    let status = { version:1, pid:int(fs.readlink('/proc/self')), mapped, advertised, audio_ready:audio,
        modem_subscribed:subscribed, acknowledgements, ready:!stopping && mapped && advertised && audio && subscribed };
    if (mapped) put('servreg-session.json',{seq,listeners,epoch,audio});
    if (!fs.writefile(RUN+'/servreg.json.new',sprintf('%J\n',status)) || !fs.rename(RUN+'/servreg.json.new',RUN+'/servreg.json')) die('cannot publish status\n');
}
function announce(state) {
    for (let k, l in listeners) {
        let tx = nextid();
        send(1,l.node,l.port,q.notification(tx,l.path,state));
        l.pending ??= {};
        if (length(keys(l.pending)) >= 32) die('unacknowledged audio state changes\n');
        l.pending[tx] = true;
        l.latest = tx;
    }
    save();
}
function refresh(force_down) {
    let a = bus.call('service','list',{name:'sdx7x-agm'})?.['sdx7x-agm']?.instances;
    let pids = [a?.agm_server?.running ? a.agm_server.pid : 0,a?.servicemanager?.running ? a.servicemanager.pid : 0];
    for (let i = 0; i < 2; i++) if (pids[i] != watched[i]) {
        watched[i] = pids[i]; dead[i] = 0;
        let line = sprintf('WATCH %d %d\n',i,pids[i]);
        if (command.write(line) != length(line)) die('cannot watch audio process\n');
    }
    let ready = !force_down && pids[0] != dead[0] && pids[1] != dead[1] && modem_online && !!a?.agm_server?.running && !!a?.servicemanager?.running &&
        fs.readfile('/sys/class/remoteproc/remoteproc0/state') == 'running\n' &&
        !!fs.stat('/dev/aud_pasthru_modem') && !!fs.stat('/tmp/mbb_agm_server_ready');
    if (ready != audio) { audio = ready; if (advertised) announce(audio ? UP : DOWN); log(audio ? 'audio UP' : 'audio DOWN'); }
    save();
}
function boot_ready() {
    let up = int(split(fs.readfile('/proc/uptime') || '0 0', ' ')[0]);
    if (up < 45) return false;
    if (fs.stat('/sys/class/power_supply/battery') && !fs.readfile('/sys/class/power_supply/battery/capacity') && up < 120) return false;
    return true;
}
function detach() {
    let path = DRIVER+'/'+DEVICE;
    if (fs.stat(path) && !fs.writefile(DRIVER+'/unbind',DEVICE)) die('native locator unbind failed\n');
    mapped = true; advertised = false;
    // The replacement owns the original full profile plus the AP audio domain.
    maps['avs/audio'] = [{name:DOMAIN,instance:166,valid:0,data:0}];
    push(maps['tms/servreg'],{name:DOMAIN,instance:166,valid:0,data:0});
    put('servreg-maps.json',maps);
    control(1,4,66,(166<<8)|1);
    control(0,4,64,(1<<8)|1);
    seen_locator = false; seen_notifier = false;
    startup.set(5000);
}
function restore_profile() {
    maps = json(sprintf('%J',PROFILE.maps));
    let session = fs.readfile(RUN+'/servreg-session.json');
    if (session) {
        let saved = q.resume(json(session),epoch);
        seq = saved.seq; listeners = saved.listeners; audio = saved.audio;
    }
    detach();
}
function baseline() {
    const services = ['tms/servreg','gps/gps_service','oempd/srv1'];
    for (let service in services) {
        let tx = nextid(); pending[tx] = service;
        send(2,peer.node,peer.port,q.packet(0,tx,33,q.tlv(1,q.texthex(service))));
    }
}
function native_reply(h) {
    let m = q.parse(h);
    if (!m || m.flag != 2 || pending[m.tx] == null) return;
    let service = pending[m.tx], ds = q.read_domains(h);
    if (ds == null) die('invalid native domain response\n');
    let expected = PROFILE.maps[service];
    if (length(ds) != length(expected)) die('native model profile changed\n');
    for (let d in ds) {
        let found = false;
        for (let e in expected) if (d.name == e.name && d.instance == e.instance && d.valid == e.valid && d.data == e.data) found = true;
        if (!found) die('unexpected native domain\n');
    }
    maps[service] = ds; delete pending[m.tx];
    // Take over immediately during remoteproc BEFORE_POWERUP (while modem.mdt
    // is still loading) so MPSS sees avs/audio as soon as it boots ~4s later.
    if (!length(keys(pending))) detach();
}
function request(id,node,port,h) {
    let m = q.parse(h);
    if (!m || m.flag != 0 || !advertised) return;
    if (id == 0) {
        if (m.mid == 33) send(0,node,port,q.domains(m,maps));
        else if (m.mid == 36) { log('received process failure report'); send(0,node,port,q.result(m,0)); }
        else send(0,node,port,q.result(m,71));
        return;
    }
    if (id != 1) return;
    let path = m.tlvs[m.mid == 32 ? 2 : 1] != null ? q.hextext(m.tlvs[m.mid == 32 ? 2 : 1]) : '';
    if (path != DOMAIN+'/avs/audio' && path != DOMAIN+'/tms/servreg') { send(1,node,port,q.result(m,41)); return; }
    let key = sprintf('%d:%d:%s',node,port,path);
    if (m.mid == 32) {
        if (length(m.tlvs[1]) != 2 || q.num(m.tlvs[1],0,1) > 1) { send(1,node,port,q.result(m,1)); return; }
        if (q.num(m.tlvs[1],0,1)) {
            if (!listeners[key] && length(keys(listeners)) >= 64) { send(1,node,port,q.result(m,5)); return; }
            listeners[key] = {node,port,path,verified:true};
        } else delete listeners[key];
        refresh(false);
        send(1,node,port,q.result(m,0,q.tlv(16,q.hx(audio ? UP : DOWN,4))));
        log(sprintf('listener node=%d service=%s enabled=%d',node,path,q.num(m.tlvs[1],0,1)));
        save();
    } else if (m.mid == 35) {
        let l = listeners[key];
        if (length(m.tlvs[2]) != 4 || !l || !l.pending?.[q.num(m.tlvs[2],0,2)]) send(1,node,port,q.result(m,48));
        else { delete l.pending[q.num(m.tlvs[2],0,2)]; acknowledgements++; if (l.latest == q.num(m.tlvs[2],0,2)) l.verified = true; send(1,node,port,q.result(m,0)); save(); }
    } else send(1,node,port,q.result(m,71));
}
function frame(line) {
    if (substr(line,0,6) == 'EPOCH ') {
        let identity = substr(line,6);
        if (length(identity)!=32 || match(identity,/[^0-9a-f]/) || (epoch && epoch!=identity)) die('relay identity changed\n');
        epoch = identity; return;
    }
    if (!epoch) return;
    if (line == 'AUDIO') { refresh(false); return; }
    if (substr(line,0,5) == 'EXIT ') {
        let e = split(line,' '), i = int(e[1]), pid = int(e[2]);
        if (i >= 0 && i < 2 && watched[i] == pid) { dead[i] = pid; refresh(true); }
        return;
    }
    let a = split(line,' ');
    if (a[0] == 'BOUND') {
        let id = int(a[1]);
        if (id < 0 || id > 2) die('invalid relay endpoint\n');
        if (bound[id]) {
            if (bound[id].node != int(a[2]) || bound[id].port != int(a[3])) die('relay endpoint changed\n');
            return;
        }
        bound[id] = {node:int(a[2]),port:int(a[3])};
        if (length(bound) == 3) {
            put('servreg-endpoints.json',bound);
            control(2,10,64,0); control(2,10,66,0); control(2,10,9,0);
        }
        return;
    }
    if (a[0] != 'RX' || length(a) != 5) die('invalid relay frame\n');
    let id = int(a[1]), node = int(a[2]), port = int(a[3]), h = a[4];
    if (port == CTRL) {
        if (length(h) < 40) return;
        let cmd = q.num(h,0,4), service = q.num(h,4,4), sn = q.num(h,12,4), sp = q.num(h,16,4);
        if (id == 2 && cmd == 4 && sn == bound[2].node) {
            if (service == 64 && sp == bound[0].port) seen_locator = true;
            if (service == 66 && sp == bound[1].port) seen_notifier = true;
            if (seen_locator && seen_notifier && !mapped && !peer && !fs.stat(DRIVER+'/'+DEVICE)) {
                // Existing relay endpoints survived this policy restart.
                restore_profile();
            }
            if (seen_locator && seen_notifier && mapped && !advertised) {
                advertised = true; startup.cancel();
                refresh(false);
                if (!object) object = bus.publish('sdx7x.servreg',{status:{call:() => json(fs.readfile(RUN+'/servreg.json'))}});
                if (!object) die('cannot publish startup barrier\n');
                log('locator and audio notifier confirmed; existing root/oem/GPS maps preserved');
            }
        }
        if (id == 2 && service == 9 && (cmd == 4 || cmd == 5)) {
            modem_node = sn; modem_online = cmd == 4;
            if (!modem_online) listeners = {};
            refresh(!modem_online);
        }
        if (id == 2 && cmd == 4 && service == 64 && sp && sp != bound[0].port) {
            if (!fs.stat(DRIVER+'/'+DEVICE) || sn != bound[2].node) die('competing locator owner\n');
            peer = {node:sn,port:sp}; baseline();
        }
        // Native locator is recreated after modem SSR. Validate and detach it
        // through the same path, keeping a single advertised locator owner.
        if (cmd == 6) {
            let cn = q.num(h,4,4), cp = q.num(h,8,4);
            for (let k,l in listeners) if (l.node == cn && l.port == cp) delete listeners[k];
            save();
        }
        return;
    }
    if (id == 2 && peer && node == peer.node && port == peer.port) native_reply(h);
    else request(id,node,port,h);
}

let boards = split(fs.readfile('/proc/device-tree/compatible') || '', '\x00');
if (index(boards,'zte,mu5252') < 0 && index(boards,'zte,mu5250') < 0) die('unsupported board\n');
fs.mkdir(RUN,0700);
loop.init();
bus = ubus.connect();
if (!bus) die('ubus unavailable\n');
// The transport instance keeps QRTR endpoints alive while policy reloads or
// crashes. Both FIFOs are root-owned. No QMI policy is implemented in C.
command = io.open(RUN+'/servreg.commands',io.O_WRONLY | io.O_NONBLOCK);
reader = io.open(RUN+'/servreg.events',io.O_RDONLY | io.O_NONBLOCK);
if (!command || !reader) die('relay FIFOs unavailable\n');
// Drain any stale or torn FIFO data left while policy was restarting before
// requesting a fresh EPOCH+BOUND synchronization header from the relay.
while (true) {
    let stale = reader.read(4096);
    if (!stale || !length(stale)) break;
}
if (command.write('SYNC\n') != 5) die('relay handshake failed\n');
let handle = loop.handle(reader,() => {
    let chunk = reader.read(4096);
    if (chunk == '') return;
    if (chunk == null) return;
    input += chunk;
    let p;
    while ((p = index(input,'\n')) >= 0) { let line = substr(input,0,p); input = substr(input,p+1); frame(line); }
    if (length(input) > 8300) die('oversized relay frame\n');
},loop.ULOOP_READ);
startup = loop.timer(5000,() => {
    // Boot-time PD clients (the battery manager in particular) resolve their
    // services through the native locator exactly once. Stealing the mapper
    // mid-boot leaves them permanently broken, so hold the takeover until
    // battery capacity reads back (when a battery exists) and the 45s boot
    // client window (including the S85 audio module probe) has passed.
    if (!boot_ready()) {
        startup.set(5000);
        return;
    }
    let up = int(split(fs.readfile('/proc/uptime') || '0 0', ' ')[0]);
    // Ignore empty lookup sentinels: the relay's autobind lookup also emits one.
    // Use the selected model profile, with same-boot subscription recovery.
    if (!mapped && !peer && !advertised && !fs.stat(DRIVER+'/'+DEVICE)) {
        // Native mapper is created by remoteproc prepare(), after this barrier.
        restore_profile();
        return;
    }
    if (!mapped && !peer && !advertised && up < 180) {
        // The firmware bound the native mapper while we waited; detach()
        // unbinds it explicitly, keeping a single locator owner.
        restore_profile();
        return;
    }
    log('startup deadline exceeded'); loop.end();
});
let listener = bus.listener('instance.*',(event,ev) => {
    if (ev?.service == 'sdx7x-servreg' && ev?.instance == 'relay' && event == 'instance.stop') { loop.end(); return; }
    if (ev?.service == 'sdx7x-agm' && (event == 'instance.stop' || event == 'instance.start')) refresh(true);
});
if (!listener) die('cannot subscribe to procd instance events\n');
function shutdown() {
    if (stopping) return;
    stopping = true; startup.cancel();
    if (advertised) announce(DOWN);
    loop.end();
}
let reload = loop.signal('SIGUSR1',() => { stopping = true; startup.cancel(); loop.end(); });
let term = loop.signal('SIGTERM',shutdown);
let intr = loop.signal('SIGINT',shutdown);
loop.run();
audio = false; mapped = false; advertised = false; save();
command.close(); reader.close();
// Stop/restart withdraws the selected implementation. Explicit uninstall or
// rollback calls restore_native after this process and its relay have exited.
exit(stopping ? 0 : 1);
