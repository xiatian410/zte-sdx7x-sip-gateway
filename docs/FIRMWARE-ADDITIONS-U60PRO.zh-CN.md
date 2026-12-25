# U60Pro（MU5250）OpenWrt 固件补全清单与来源

> 说明：当前 U60Pro 运行 mu5250-openwrt-dev 固件（内核 6.12.118）。本文列出为使
> zte-sdx7x-sip-gateway（SIP 蜂窝网关）通话音频链路完整工作，固件编译/打包侧
> 需要补全、需要修复、以及已经具备的组件，并注明每项的来源。

---

## 一、必补：AudioReach 用户态运行时 → `/opt/qti-audio/`

**唯一缺失的核心组件**——没有它通话必然无声（语音桥 `dlopen libpal.so` 直接失败）。

| 项 | 内容 |
|---|---|
| **补什么** | 79 个文件：`bin/`（agm_server、servicemanager、agmhostless、hal_voice_test、agmplay/agmcap、qtitiny\*）、`lib/`（libpal、libagm 全家、libar_gsl/osal/util、libgpr、libspf、libacdb、libtinyalsa 等 25 个 + 12 个安卓基库）、`etc/`（card-defs.xml、mixer_paths.xml、resourcemanager.xml、acdbdata/IDP 校准库） |
| **来源** | **原厂 `system_b.img`（工厂系统镜像）的 `/usr/bin`、`/usr/lib`、`/etc`**——高通 AudioReach/AGM 私有闭源二进制，**无法自行编译**，只能从原厂镜像提取。仓库和固件源码里不应出现原件，构建时用 `tools/extract-topflow-agm.sh <p58_system.img>` 现场提取打包 |
| **建议形态** | 做成固件包（如 `qti-audio-runtime`）打进系统，或并入 base-files；目标路径 `/opt/qti-audio`。`/etc` 下的 4 个符号链接（acdbdata、card-defs.xml、mixer_paths.xml、resourcemanager.xml）由 `sdx7x-agm` 启动脚本自动创建，固件只需保证文件在位 |
| **授权注意** | 高通私有组件（含安卓基库），随固件分发属厂商内部集成，不入 Git、不进公开发布物 |

### 各组件作用速查

| 类别 | 文件 | 用途 |
|---|---|---|
| bin | `agm_server` | AudioReach 图管理服务（核心）。管理 ADSP 音频图的创建/会话/元数据，语音桥通过 binder 调它开语音流。没有它 `/tmp/mbb_agm_server_ready` 不出现，网关判定音频不可用 |
| bin | `servicemanager` | Binder 服务管理器。agm_server 依赖 Android binder IPC 对外服务（`sdx75-audio load` 挂 binderfs 即为此） |
| bin | `agmhostless` | 启动 hostless 会话（DSP 内部音频链路）的工具。原厂用它保活 AUXPCM/TDM 硬件链路 |
| bin | `hal_voice_test` | 原厂语音通话流常驻工具（VSID 0x11C05000=VOICEMMODE1，设备=SPEAKER+MIC）。原厂通话路径开机即预热语音流，与语音桥职责相同，是重要参照 |
| bin | `agmplay` / `agmcap` | AGM 播放/采集测试工具（音频文件↔AGM 会话） |
| bin | `qtitiny\*` | tinyalsa 的 QTI 扩展工具（播放/采集/混音/PCM 查询） |
| lib | **`libpal.so`** | **Platform Audio Library——全套核心**。`pal_stream_open(VOICE_CALL)` 打开蜂窝语音流（VOICEMMODE↔AUXPCM）、挂接上下行 PCM。缺它桥启动报 `ERR:libpal_missing` |
| lib | `libagm.so` + 6 插件 | AGM 客户端库 + ALSA 插件（pcm/mixer/compress × 常规/passthrough），passthrough 变体供 hostless 场景 |
| lib | `libagm*wrapper/proxy/mixer` | AGM 服务的 binder 封装层 |
| lib | `libar_gsl/osal/util.so` | AudioReach 框架（图信号库/OS 抽象/工具）——PAL→GSL→ADSP 的图形操作引擎 |
| lib | `libgpr.so` / `libspf.so` | GPR 报文路由 + SPF 用户态，与内核 `gpr_dlkm`/`spf_core_dlkm` 配对，与 ADSP 收发协议报文 |
| lib | `libacdb.so` / `libacdbdata.so` | ACDB 声学校准加载器——决定图的拓扑/参数（GKV/CKV） |
| lib | `libtinyalsa.so` / `libtinycompress.so` | PCM/压缩流访问库（AGM 插件底层） |
| lib | `libsndcardparser.so` | 解析 `card-defs.xml` |
| lib | `libats.so` / `libaudio_log_utils.so` | 音频诊断服务客户端 + 日志工具 |
| lib | 安卓基库 12 个 | `libbinder`（binder IPC 核心）、`libdmabufheap`/`libion`（音频共享内存）、`libcutils`/`libutils`/`libbase`、`libaudioroute`、`libstdc++`/`libexpat`/`libfts`/`libpcre2`、`libselinux` 等。缺一不可，否则上层库全部加载失败 |
| etc | `card-defs.xml` | 声卡/PCM 端点定义表 |
| etc | `mixer_paths.xml` | 混音器路径表（音量/路由控件组合） |
| etc | `resourcemanager.xml` | 流类型↔硬件后端映射、并发策略（`pal_stream_open` 据此选后端） |
| etc | `acdbdata/IDP/acdb_cal.acdb` | 声学校准数据库本体——语音图在 DSP 侧的"图纸" |

---

## 二、必修：6.12 内核音频驱动 bug（oops）

| 项 | 内容 |
|---|---|
| **修什么** | **`kmod-sdx75-audio` 内核模块的 sysfs use-after-free**：agm_server 写某个 sysfs 属性时内核崩（`pc: sysfs_kf_write`，访问到 stub_dlkm 区已失效的页表项）。一次崩溃即让整个音频栈挂死，`pal_stream_open` 从此永久阻塞 |
| **来源** | **固件自己的 6.12 音频驱动移植代码**（machine/stub/platform/audio_prm 等 dlkm 模块源码树）。可对照原厂 5.15 驱动同名逻辑排差 |
| **证据** | 完整回溯存于设备 `/root/audio-oops.txt`；触发路径 = 通话建立时语音桥开会话（PRM 的 `apm ready check` sysfs 写入附近） |
| **备注** | 是否与模块卸载重载实验有关尚未定论；但 sysfs 属性指向失效内存本身即驱动缺陷，dev 固件应修 |

---

## 三、建议补（基础设施，OpenWrt 官方源）

| 组件 | 补到哪 | 来源 | 为什么 |
|---|---|---|---|
| **`px5g-mbedtls`** | 固件默认包 | OpenWrt packages feed（官方） | uhttpd 生成 HTTPS 自签证书的工具。没有它 → 443 不监听 → 网页电话无法使用麦克风（浏览器强制 HTTPS）。装上即自动生成 `/etc/uhttpd.crt/.key` |
| `openssh-sftp-server` | 可选（开发版建议带） | OpenWrt packages feed | SSH SFTP 传文件（部署 APK/运行时包）；生产版可不带 |
| `ucode` + `ucode-mod-fs/io/uloop/ubus`、`jsonfilter`、`rpcd`、`luci-base` | 确认已在 | OpenWrt base / packages feed | SIP 网关 APK 的运行依赖（包的 `depends` 已声明，固件源保证可解析即可） |

---

## 四、已有、无需再补（确认在位即可）

| 组件 | 现状 | 来源 |
|---|---|---|
| 内核音频驱动栈（machine/platform/stub/q6/gpr/spf_core/audio_prm/audio_pkt/audpkt_ion/snd_event 等 13 模块 + `sdx75-audio` 命令） | ✅ 2026-12-23 固件已带（kmod-sdx75-audio / -alsa） | 固件内核构建（vendor 移植） |
| binderfs / `/dev/binder`（agm_server 的 IPC 底座） | ✅ `sdx75-audio load` 自动挂载 | 内核 CONFIG_ANDROID_BINDER + 固件脚本 |
| GPR/modem_apps 通道、`/dev/aud_pasthru_modem`、`/dev/dma_heap/qcom,audio` | ✅ 在位 | 内核（qcom sdx 平台） |
| **ADSP/Modem 非 HLOS 固件**（语音图拓扑、GKV/CKV 定义在 ADSP 镜像里） | ✅ 沿用原厂 modem 分区 | 原厂非 HLOS 分区——**dev 固件切勿裁剪/替换**，语音图全靠它 |
| 声卡驱动（sdxtavili2ssndc，AUXPCM LPAIF） | ✅ 在位 | 同内核音频栈 |
| FXS 电话口相关模块（si3217x_voice、zte_tdm、kudp 等） | ❌ 不需要 | 原厂 `start_audio_zte.sh` 是物理电话口（SLIC）方案，SIP 网关路径用不到 |

---

## 总结

> **从原厂 system_b.img 提取 AudioReach 用户态运行时（79 个闭源文件）打进固件 → 修 kmod-sdx75-audio 的 sysfs 崩溃 bug → 加上 OpenWrt 官方的 px5g**；内核驱动栈、ADSP 固件、基础依赖均已具备。
>
> 三件事里前两件决定通话能不能响，第三件决定网页电话能不能用麦克风。
