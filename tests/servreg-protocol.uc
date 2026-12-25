'use strict';
import * as q from '../openwrt/root/usr/share/e5-sip/servreg/protocol.uc';
let tests = 0;
function check(x,msg) { tests++; if (!x) die('FAIL '+msg+'\n'); }
check(q.num('ffffffff',0,4) == 4294967295,'uint32');
check(q.hx(0x1fffffff,4) == 'ffffff1f','state encoding');
check(q.hextext(q.texthex('msm/adsp/audio_pd/avs/audio')) == 'msm/adsp/audio_pd/avs/audio','service path');
const maps = {
    'tms/servreg': [
        {name:'mdm/modem/root_pd',instance:165},
        {name:'mdm/modem/oem_pd',instance:165},
        {name:'msm/adsp/audio_pd',instance:166}
    ],
    'avs/audio': [{name:'msm/adsp/audio_pd',instance:166}],
};
let request = q.parse(q.packet(0,512,33,q.tlv(1,q.texthex('avs/audio'))));
check(request.tx == 512 && request.mid == 33,'QMI header');
let reply = q.domains(request,maps), ds = q.read_domains(reply);
check(length(ds) == 1 && ds[0].name == 'msm/adsp/audio_pd' && ds[0].instance == 166,'domain response');
request = q.parse(q.packet(0,513,33,q.tlv(1,q.texthex('tms/servreg'))));
ds = q.read_domains(q.domains(request,maps));
check(length(ds) == 3 && ds[0].name == 'mdm/modem/root_pd' && ds[1].name == 'mdm/modem/oem_pd','preserve native domains');
request = q.parse(q.packet(0,514,33,q.tlv(1,q.texthex('tms/servreg'))+q.tlv(16,q.hx(2,4))));
let m = q.parse(q.domains(request,maps));
check(q.num(m.tlvs[16],0,2) == 3 && q.num(m.tlvs[18],0,1) == 1,'offset response');
request = q.parse(q.packet(0,515,33,q.tlv(1,q.texthex('tms/servreg'))+q.tlv(16,q.hx(99,4))));
m = q.parse(q.domains(request,maps));
check(q.num(m.tlvs[18],0,1) == 0,'offset past end');
request = q.parse(q.packet(0,516,33,q.tlv(1,q.texthex('unknown/service'))));
check(length(q.read_domains(q.domains(request,maps))) == 0,'unknown service');
request = q.parse(q.packet(0,517,33,''));
check(q.parse(q.domains(request,maps)).tlvs[2] != '00000000','missing required field');
request = q.parse(q.packet(0,518,33,q.tlv(1,q.texthex('avs/audio'))+q.tlv(16,'00')));
check(q.parse(q.domains(request,maps)).tlvs[2] != '00000000','invalid offset length');
for (let h in ['', '0001002100050001', '00010021000300010900', '00010021000600010000010000', '00010021000000zz']) check(q.parse(h) == null,'malformed packet '+h);
m = q.parse(q.notification(65535,'msm/adsp/audio_pd/avs/audio',0x0fffffff));
check(m.flag == 4 && m.mid == 34 && q.num(m.tlvs[1],0,4) == 0x0fffffff && q.num(m.tlvs[3],0,2) == 65535,'state notification');
for (let i = 0; i < 256; i++) {
    let h = q.packet(0,i+1,33,q.tlv(1,q.texthex('avs/audio')));
    for (let j = 0; j < length(h)-2; j += 2) check(q.parse(substr(h,0,j)) == null,'truncation');
}
let snapshot = {epoch:'native-one',audio:true,seq:7,listeners:{x:{verified:true,pending:{'7':true}}}};
let resumed = q.resume(snapshot,'native-one');
check(resumed.audio && resumed.listeners.x.verified,'retain actual confirmation while native descriptors survive');
resumed = q.resume(snapshot,'native-two');
check(!resumed.audio && !resumed.listeners.x.verified && !length(keys(resumed.listeners.x.pending)),'rebound ports cannot inherit confirmation');
check(snapshot.listeners.x.verified,'resume does not corrupt prior journal');
resumed = q.resume(snapshot,null);
check(!resumed.audio && !resumed.listeners.x.verified,'missing native identity cannot establish readiness');
printf('PASS %d protocol assertions\n',tests);
