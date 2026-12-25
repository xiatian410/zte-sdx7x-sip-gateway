# ZTE TopFlow (MU5252 / Qualcomm SDX75) 适配与内核缺口清单

本文档记录 `zte_sdx7x-sip-gateway` 在 **ZTE TopFlow (MU5252 / Qualcomm SDX75)** OpenWrt 实机与原厂分区备份（`BD_ENCNTESTMU5252V1.0.0B01`）上的实测证据、适配架构以及当前内核缺失清单。

## 1. 实机与原厂对照（已采集证据）

| 项目 | 当前 TopFlow OpenWrt 实机 | 原厂备份 (`p58_system.img` / `p43_boot.img`) |
| --- | --- | --- |
| 内核 | `Linux 6.12.118 #0 SMP PREEMPT aarch64` | `Linux 5.15.194-perf aarch64` |
| 发行版 | `OpenWrt 25.12-SNAPSHOT` (`sdx75/topflow`) | ZTE ZWRT (`OpenWrt 23.05.4`) |
| 设备树 Compatible | `zte,mu5252`, `qcom,sdx75` | `SDXPINN IDP MBB (SDX75)` |
| Remoteproc | `remoteproc0` (`modem`) `running`（无独立 ADSP，SPF 音频跑在 MPSS 内） | 同左 |
| 通话控制 | `qrtr://3` 已暴露 **QMI Voice (`Service 9, Port 79`)**，已验证支持 `DIAL(0x0020)` / `END(0x0021)` / `ANSWER(0x0022)` / `BURST_DTMF(0x0028)` / `IND_REG(0x002C)` / `ALL_CALL_STATUS_IND(0x002E)` / `GET_ALL_CALL_INFO(0x002F)` / `BIND_SUB(0x003C)` | QCRIL + QMI Voice |
| AT 通道 | `/dev/at_mdm0 -> /dev/rpmsg0`（GLINK `DS`）；`/usr/bin/u60pro-at` 仅允许只读查询（`AT...?`） | `at_server` |
| 短信通道 | `/usr/bin/u60pro-qmi`（`sms-list` / `sms-send` / `sms-read` / `sms-delete`）+ `u60pro-celld` 缓存 `/tmp/u60pro-cell.json` + `/usr/sbin/tf-sms` | QMI WMS |
| 音频 GLINK 通道 | `4080000.remoteproc:glink-edge.modem_apps.-1.-1` **已由 MPSS 广播，但 `driver=` 为空（未绑定）** | DTB `qcom,gpr` 绑定 `qcom,glink-channels = "modem_apps"` + `spf_core` |
| ALSA / 声卡 | `/proc/config.gz` 仅有 `CONFIG_SOUND=y`，**无任何 `CONFIG_SND*`**，无 `/dev/snd`、无 `/proc/asound` | `sdxtavili2ssndc` + `agm_server` + `libagm_pcm_plugin.so` + `/etc/card-defs.xml`（`VOICEMMODE1p/1c`、`VOICEMMODE2p/2c`、`PCM100..112`） |

## 2. 本仓库已完成的 SDX7x 适配

1. **平台识别** (`internal/platform/platform.go`)：通过 `/proc/device-tree/compatible` 识别 `zte,mu5252`（`topflow`）、`zte,mu5250`（`u60pro`）、`qcom,sdx75`、`qcom,sdx72`，自动切换 `sdx7x` 后端。
2. **原生 QMI Voice over QRTR 通话控制** (`internal/sdx7x/qrtr_linux.go`, `qmi_voice.go`, `backend.go`)：
   - 直接通过 Linux `AF_QIPCRTR`（`42`）套接字发现并连接 QMI Voice Service (`0x09`)；
   - 不占用 `/dev/at_mdm0`，不引入 AT 轮询，实时订阅 `QMI_VOICE_ALL_CALL_STATUS_IND` (`0x002E`) 驱动去电/来电/接听/挂断/DTMF。
3. **短信适配** (`internal/sdx7x/sms.go`)：
   - 复用 TopFlow 现有 `/usr/bin/u60pro-qmi -S <1|2> sms-send` 发送短信；
   - 监听 `/tmp/u60pro-cell.json`（`u60pro-celld` 缓存）转发收件短信给 Linphone / Open API，不删除或修改原机短信状态。
4. **AudioReach / TinyALSA 双向语音桥接** (`internal/media/sdx7x_media.go`, `native/sdx7x-audio/sdx7x_audio_bridge.c`)：
   - Go 侧实现完整的 RTP/PCMU（G.711 µ-law）双向收发、对称 RTP、`Tap` 录音分流（兼容网页电话、语音信箱与通话录音）和 `media.json` 验证门控；
   - 原生 C 桥接程序 `/usr/libexec/sdx7x-audio-bridge` 通过 `dlopen("libtinyalsa.so")` 对接虚拟声卡 `100`（`sdxtavilvirtualsndcard`，`VOICEMMODE1p`/`1c`、`VOICEMMODE2p`/`2c`、`PCM100..114`），支持 8 kHz / 16 kHz 自动重采样，并在硬件/AGM 启动成功后输出 `READY` 握手信号。
5. **一键构建与原厂 AGM 运行时提取**：
   - 构建与测试：`python3 tools/build-sdx7x.py`（交叉编译 `e5-sip-gateway` + `sdx7x-audio-bridge` 并打包为 OpenWrt `.tar.gz`）；
   - 提取私有的原厂 AudioReach 运行时（不入库）：`bash tools/extract-topflow-agm.sh <p58_system.img> out/topflow-agm-runtime.tar.gz`，解压至设备根目录 `/` 后启动 `/etc/init.d/sdx7x-agm start` 即可拉起 `sdx75-audio load` + `agm_server`（2026-12-23 固件起命令统一命名为 `sdx75-audio`，旧名 `tf-audio` 仍可使用；本插件优先调用新名并自动回退旧名）。

## 3. 内核缺失清单（补齐后即可打通语音 PCM）

当前 6.12.118 内核中，`CONFIG_QRTR=y`、`CONFIG_QRTR_SMD=y`、`CONFIG_RPMSG_QCOM_GLINK_SMEM=y` 已就绪，**唯独缺少整个音频与 AudioReach/GPR 栈**。

### 必补基础内核选项（两条音频路线都需要）

```kconfig
# ALSA 核心与 ASoC
CONFIG_SOUND=y
CONFIG_SND=y
CONFIG_SND_TIMER=y
CONFIG_SND_PCM=y
CONFIG_SND_HWDEP=y
CONFIG_SND_SOC=y
CONFIG_SND_DYNAMIC_MINORS=y
CONFIG_SND_CTL_FAST_LOOKUP=y
# 可选：离线/环回自测用
CONFIG_SND_ALOOP=m

# DMA-BUF / Heap（AudioReach 共享内存缓冲必需）
CONFIG_DMA_SHARED_BUFFER=y
CONFIG_DMABUF_HEAPS=y
CONFIG_DMABUF_HEAPS_SYSTEM=y

# 高通 PDR / 子系统通知辅助
CONFIG_QCOM_PDR_HELPERS=y
CONFIG_QCOM_PD_MAPPER=m
```

### 音频数据面两条可选路线

#### 路线 A：主线 Linux 6.12 `qcom,gpr` + `snd-soc-qdsp6` (AudioReach Q6APM)
适合纯主线化维护，需补以下配置与 DTS：
```kconfig
CONFIG_QCOM_APR=y
CONFIG_QCOM_GPR=y
CONFIG_SND_SOC_QDSP6=m
CONFIG_SND_SOC_QDSP6_COMMON=m
CONFIG_SND_SOC_QDSP6_APM=m
CONFIG_SND_SOC_QDSP6_APM_DAI=m
CONFIG_SND_SOC_QDSP6_APM_LPASS_DAIS=m
CONFIG_SND_SOC_QDSP6_PRM=m
CONFIG_SND_SOC_QDSP6_PRM_LPASS_CLOCKS=m
CONFIG_SND_SOC_QCOM_COMMON=m
CONFIG_SND_SOC_AUDIO_GRAPH_CARD2=m
```
DTS（在 `4080000.remoteproc` 的 `glink-edge` 下添加）：
- `gpr` 节点：`compatible = "qcom,gpr"; qcom,glink-channels = "modem_apps"; qcom,domain = <GPR_DOMAIN_MODEM>;`
- 其下挂 `q6apm` / `q6prm` 与 `sound` 声卡节点。

> **注意**：主线 6.12 的 `q6apm` 主要覆盖媒体 PCM/LPASS，对高通 AudioReach **蜂窝语音通话拓扑（Voice Call / Incall Record / Incall Music Uplink Injection）** 需要对应的 ACDB / Voice Graph 支持。

#### 路线 B（与原厂 TopFlow 100% 一致，推荐用于蜂窝语音 PCM 注入/采集）
原厂 TopFlow (`p58_system.img`) 的音频模块栈位于 `/lib/modules/audio/`：
1. `soc/snd_event_dlkm.ko`
2. `dsp/q6_dlkm.ko`, `dsp/q6_pdr_dlkm.ko`, `dsp/q6_notifier_dlkm.ko`
3. `ipc/gpr_dlkm.ko`（绑定 GLINK `modem_apps`）
4. `dsp/spf_core_dlkm.ko`, `dsp/audio_prm_dlkm.ko`, `dsp/audpkt_ion_dlkm.ko`
5. `ipc/audio_pkt_dlkm.ko`（提供用户态 GPR 透传设备，供 `libar_gsl` / `agm_server` 加载 `/etc/acdbdata/IDP/acdb_cal.acdb` 与 `/etc/card-defs.xml`）
6. `asoc/codecs/stub_dlkm.ko`, `asoc/platform_dlkm.ko`, `asoc/machine_dlkm.ko`

在 6.12 内核上只需补齐上述基础 ALSA + `DMABUF_HEAPS` + `audio_pkt` / `gpr`（或移植精简版 `audio_pkt_dlkm` + `gpr_dlkm` / `spf_core` + virtual ALSA PCM），即可复原 `VOICEMMODE1p` / `VOICEMMODE1c`（8 kHz / 16 kHz PCM）或直接走 AGM/GSL 音频桥接。
