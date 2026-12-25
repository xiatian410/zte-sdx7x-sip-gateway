# ZTE SDX7x (TopFlow/MU5252 和 U60Pro/MU5250) SIP 蜂窝网关

在已移植 OpenWrt 的 Qualcomm SDX7x 设备上，将蜂窝语音和短信接入 Linphone 等 SIP 客户端，并通过 LuCI 管理网关。插件适用于可信 IPv4 局域网；通话控制使用 QMI Voice over QRTR，语音媒体通过 AudioReach／TinyALSA 桥接，短信复用设备现有的 `u60pro-qmi` 与短信缓存。

**源码参考与来源**：[kanoqwq/mifi-sip-openwrt](https://github.com/kanoqwq/mifi-sip-openwrt)。迁移来源、文件记录和上游许可信息见 [ORIGIN.json](ORIGIN.json)。

## 适配范围

- ZTE TopFlow（MU5252／Qualcomm SDX75）
- ZTE U60Pro（MU5250／Qualcomm SDX75）

目标软件包架构为 `aarch64_generic`。设备固件需要提供可用的 QMI Voice／`AF_QIPCRTR`、`u60pro-qmi` 与短信缓存、AudioReach／PAL 用户态运行时，以及匹配的内核音频驱动。仓库不包含原厂闭源运行时、设备分区镜像、账号、密钥或通话数据。

U60Pro（MU5250）的 AudioReach PAL 双向语音和独立下行语音信箱采集已完成实机验证。TopFlow（MU5252）的音频栈和实机双向语音仍需按具体固件验证；媒体后端未通过验证时，网关不会发起或自动接听无声通话。详见 [TopFlow 适配与内核缺口](docs/SDX75-TOPFLOW-PORT.zh-CN.md) 和 [U60Pro 固件补全清单](docs/FIRMWARE-ADDITIONS-U60PRO.zh-CN.md)。

## 功能

| 功能 | 使用方式 |
| --- | --- |
| SIP 客户端 | 使用 Linphone 等兼容客户端，通过 UDP 或 TCP 注册。支持蜂窝来去电、PCMU 音频、DTMF，以及已注册 SIP 账号之间的内线互拨。 |
| 通话控制 | 通过 Linux `AF_QIPCRTR` 直接连接高通 QMI Voice，事件驱动处理拨号、接听、挂断和 DTMF，不占用 `/dev/at_mdm0`，不引入 AT 轮询。 |
| 短信 | 通过 SIP MESSAGE 提交和接收短信。发送复用 `/usr/bin/u60pro-qmi`，接收读取 `u60pro-celld` 的 `/tmp/u60pro-cell.json`，不删除或改写设备原短信状态。 |
| 网页电话 | 通过 LuCI 使用 HTTPS 和 WebRTC 拨打、接听及挂断，支持联系人、通话记录、回拨和本地按键音。 |
| 语音信箱与录音 | 可按槽位设置自动接听条件、提示音、留言和通话录音，并在 LuCI 回放、下载和整理。语音信箱和自动录音默认关闭。 |
| 开放 API | 可启用 HTTPS 接口与可续接的 SSE 事件。应用密钥可限制权限、槽位和有效期。 |

LuCI 界面支持简体中文、英语和土耳其语。

## 快速开始

1. 使用 `python3 tools/build-sdx7x.py` 构建与目标固件匹配的 APK，或安装已有的匹配软件包。在 LuCI 打开 **服务 → SIP 蜂窝网关**，设置实际的局域网监听地址，再启用网关；首次安装时服务默认关闭。
2. 创建 SIP 账号并选择 **槽位 0（IMEI1）** 或 **槽位 1（IMEI2）**。配置中的 `sim: 0/1` 对应这两个逻辑槽位，通话期间固定使用选定槽位。
3. 在 Linphone 添加第三方 SIP 账号，填写用户名、密码、监听 IP 和端口，选择 UDP 或 TCP，并启用 PCMU。也可在 LuCI 生成五分钟有效的绑定二维码，交给预期客户端扫描。[Linphone 绑定说明](docs/LINPHONE-BINDING.zh-CN.md)
4. 使用网页电话时，通过 HTTPS 打开 LuCI，允许麦克风访问，并等待 AudioReach 媒体后端就绪。[网页电话与语音信箱](docs/WEB-PHONE-VOICEMAIL.zh-CN.md)

## 兼容与验证

网关只面向可信局域网 IPv4，不实现公网穿透、SIP TLS／SRTP、呼叫保持、转接或会议。SIP 客户端使用 UDP／TCP 和 RTP；网页电话使用 HTTPS 和 WebRTC；管理 HTTP 绑定回环地址，由 LuCI／rpcd 完成鉴权。

每次最多桥接一通蜂窝电话。拨号、接听、语音信箱和录音均要求本机媒体后端就绪。不同固件的内核、AudioReach 运行时和音频拓扑可能不同，应按目标设备分别验证双向语音、来电、网页电话、录音及短信流程。[媒体验证步骤](docs/HARDWARE-VALIDATION.zh-CN.md)

原厂 AudioReach 用户态组件可能涉及厂商授权，不随仓库或公开软件包分发。需要时使用 [运行时提取工具](tools/extract-topflow-agm.sh) 从自有原厂镜像准备私有运行环境；提取产物只应保存在测试设备或私有构建环境。

## 构建与离线验证

在 Linux 或 WSL 下准备 Python 3、Node.js、`go.mod` 指定的 Go 工具链、C 编译器和 `ucode`。Go 依赖已收录在 `vendor/`。仅运行离线检查：

```sh
python3 tools/build-sdx7x.py --test-only
```

生成可安装的 OpenWrt v3 APK：

```sh
python3 tools/build-sdx7x.py
```

构建会交叉编译网关、AudioReach 桥接与 QRTR 中继，需要 `zig cc`（默认查找 `~/zig/zig`）或 `aarch64-linux-musl-gcc`。APK 打包默认使用已有的 Docker 卷 `e5-openwrt-src` 和镜像 `ubuntu:26.04`，可通过 `--sdk-volume`、`--builder-image` 指定本机已有环境。产物位于 `release/<任务>/`，其中包含 `.apk` 与 `APK-BUILD.json`。

离线检查不连接设备，也不代替真实通话和听感验收。

## 文档与许可

- [结构与验证边界](docs/ARCHITECTURE.zh-CN.md)
- [TopFlow 适配与内核缺口](docs/SDX75-TOPFLOW-PORT.zh-CN.md)
- [U60Pro 固件补全清单](docs/FIRMWARE-ADDITIONS-U60PRO.zh-CN.md)
- [通话录音、语音信箱与内线互拨](docs/RECORDING-AND-INTERNAL-CALLS.zh-CN.md)
- 开放 API：[简体中文](docs/OPEN-API.zh-CN.md)、[English](docs/OPEN-API.en.md)、[Türkçe](docs/OPEN-API.tr.md)

项目按 [GPL-3.0](LICENSE) 授权。来源与迁移记录见 [ORIGIN.json](ORIGIN.json)，随附依赖遵循各自许可证。
