# ESP32-C3 采集器与 Android 配网

## 使用

1. 安装配网 APK，打开手机蓝牙。在应用内点「扫描配网二维码」，也可以点「搜索附近的采集器」并输入设备串口显示的 16 位配网码。
2. 选择设备扫描到的 2.4 GHz Wi‑Fi，在手机上输入路由器密码。ESP 拿到 IP 后显示配网完成，成功配置保存在设备上。
3. 初次启动的配网码通过 USB 串口输出，窗口为 10 分钟。过期或更换 Wi‑Fi 时，在设备正常运行期间按住 BOOT 约 4 秒再松开，生成新的配网码。
4. 在 App 的 BLE 配网结束页复制「采集器连接码」，在网关的「设备管理」发现采集器、填入连接码并绑定。采集器接入局域网后，HTTPS 采样、对时、日志和补传都走 Wi-Fi。已有 USB 历史可在原设备上使用「切换到 Wi-Fi」接续。

使用新版 Android 配网 App，可在每次打开配网窗口时添加一个 Wi‑Fi，最多保存 8 个。固件会读取升级前保存的网络。相同网络名更新密码；名额用满后保留现有网络，可更新已保存的网络。启动时优先尝试最后添加或更新的 Wi‑Fi，连接失败会轮换尝试其它已保存网络。候选网络取得 IP 后才写入收藏列表，App 收到保存确认后显示 `已保存` 和当前数量。

GPIO8 蓝灯每亮 0.5 秒、灭 0.5 秒表示 Wi‑Fi 尚未取得 IP 或已断开。取得 IP 后，采样正常时常亮，预热及采样异常时熄灭。

配网使用 ESP-IDF 统一配网的 BLE Security 2。手机在配网期间可以向 ESP 同步一次时间。已有 Wi-Fi 的设备在配网连接断开约 5 秒后会尝试恢复已保存的网络。已连接的 App 在 Wi-Fi 配置失败后有约 30 秒可重新尝试。

局域网绑定的网关在连接、ESP 重启及之后每 15 分钟用本机 UTC 时钟对时。设备取得 Wi-Fi IP 后可独立使用公网 SNTP，依次尝试 `ntp.aliyun.com`、`ntp2.tencent.com` 和 `time.cloudflare.com`，需允许出站 UDP 123 及 DNS 查询。30 分钟内有网关对时记录时优先使用网关时钟。尚未校时的记录仍会写入 Flash，导出的 UTC 列留空，启动编号和开机秒数仍可用。

HTTPS 服务使用设备的持久证书，网关从连接码获取设备公钥指纹。采集器只保存一个网关归属。更换网关时可以在手机的 BLE 配网入口读取连接码并选择「解除网关绑定」，设备会更新连接码。也可以在一次性刷机接线期间向 USB 串口发送 `COLLECTOR_CTL LINK` 读取连接码。

## 传感器与存储

PMS5003T 接线使用 VCC→5V、GND→GND、TXD→GPIO4。采集器每 2 秒保存一次新收到的有效样本，五项数据是 PM1.0、PM2.5、PM10、温度、相对湿度。预热和缺少新 UART 帧的周期会跳过。每个 Flash 记录都有 CRC。历史按扇区循环覆盖最早的记录，优先续写已有扇区。新采样和新事件共用启动编号。

| Flash 区域 | 地址 | 大小 |
| --- | ---: | ---: |
| OTA 状态 | `0xF000` | 8 KiB |
| 设备事件 `events` | `0x12000` | 56 KiB |
| `ota_0` | `0x20000` | 1600 KiB |
| `ota_1` | `0x1B0000` | 1600 KiB |
| 历史记录 `samples` | `0x340000` | 768 KiB |

32 字节的扇区头后存放 254 条 16 字节记录。重启或时钟跳变时通常只增加一条时间基准记录。正常连续运行时，即使有一个扇区正在覆盖也能保留约 4.85 万条，约 27 小时。新版网关可以通过 Wi-Fi 补读新格式记录，`collector_tools.py decode` 可以导出两种格式。已有 OTA 分区，首次从旧固件升级时使用有线刷机。

设备事件独立循环保存，每条 32 字节并带 CRC。启动、Wi-Fi 连接和断开、配网结果、对时、传感器及采样存储故障会写入该区域。无损坏时，覆盖时仍可保留至少 1,664 条较新的事件，最多保存 1,792 条。管理网页可读最近 64 条。完全断电后的校时前事件保留启动编号和开机秒数。

## SSD1683 墨水屏

固件上电后显示 400×300 采集页面。概览、大字和趋势布局每 5 分钟刷新，采样仍每 2 秒保存。首次获得有效读数、按键切页和配网结束会请求立即刷新。`0xF7` 按面板测得的温度加载出厂波形。每次刷完屏幕进入休眠并保留画面。

断开 USB 和其他供电后，按 v1.5 转接板的排针丝印接线。

| 转接板 | ESP32-C3 |
| --- | --- |
| 3V3 | 3V3（仅 3.3 V，禁止接 5 V） |
| GND | GND |
| SCK / SCL | GPIO6 |
| SDA / DIN | GPIO7（SPI MOSI） |
| CS1 / SS | GPIO10 |
| DC | GPIO3 |
| RST / RESET | GPIO5 |
| BUSY | GPIO1 |
| CS2 | 悬空 |

GPIO4 用于 PMS5003T，GPIO8 用于板载状态灯。接好后重新上电，串口显示 `Full refresh started (0xf7)`，刷完后显示 `Page refreshed; panel asleep`。若 BUSY 超时，先检查屏幕排线、3.3 V 供电及 GPIO1 连线，再按 RESET 重试。

左键接 GPIO0 和 GND，右键接 GPIO20（部分开发板标为 RX）和 GND。使用常开瞬时按键，固件启用内部上拉。左键切换布局，右键打开或退出设备页，在设备页长按右键 4 秒并松开后开启配网。首次配网也可直接用 App 扫描屏上的临时码。[页面和按键设计](epaper_ui_design.md)

串口还会记录 SSD1683 的内置温度、出厂波形版本和 VCOM 编码。读回失败时会提示，页面会继续刷新。

界面文字按实际显示尺寸生成单色位图。修改 `render_epaper_labels.py` 中的文字后，用安装了 Pillow 的 Python 重新生成字形，再构建固件。[Atkinson Hyperlegible Next 字体](https://github.com/googlefonts/atkinson-hyperlegible-next/tree/5d633f80fc654ef5fffa7cfc257528685158dcef/fonts/variable) · [Noto Sans CJK SC 字体](https://github.com/notofonts/noto-cjk/tree/main/Sans/OTF/SimplifiedChinese)

```powershell
python render_epaper_labels.py 'AtkinsonHyperlegibleNext[wght].ttf' NotoSansCJKsc-Bold.otf
```

## 构建和本地工具

- ESP 端在 ESP-IDF 6.1.1 环境下用 `idf.py build` 构建。空板用 `idf.py -p COM5 flash`。沿用现有配网和数据且要加入事件分区时，核对现有分区表和启动槽后，只写分区表和当前应用槽。Linux 下换成实际的 USB 串口名。
- Android 端用 Android Studio 打开 `collector_android`，或在 JDK 17+ 和 Android SDK 35 环境下运行 `gradlew.bat :app:assembleDebug`。支持 Android 8.0 或更新版本。
- 本机生成新二维码需要 `pyserial` 和 `qrcode[pil]`。运行 `python collector_tools.py qr --port COM5`，然后让设备进入配网窗口。
- 用 `python -m esptool --chip esp32c3 -p COM5 read-flash 0x340000 0xc0000 samples.bin` 读取历史区，用 `python collector_tools.py decode samples.bin samples.csv` 导出最新 43,200 条。读取 Flash 会暂时重启设备。
- 用 `python -m esptool --chip esp32c3 -p COM5 read-flash 0x12000 0xe000 events.bin` 读取事件区，再用 `python collector_tools.py decode-events events.bin events.csv` 导出日志。串口应先从网关释放。
- 排查颗粒物连续报零时，暂时释放网关的串口，用 `python collector_tools.py raw-pms --port COM5` 读取校验通过的实时传感器帧。字段依次给出标准颗粒物浓度、环境浓度，以及粒径 ≥0.3、≥0.5、≥1.0、≥2.5 μm 的每 0.1 L 计数。诊断从内存读取最近的原始帧，不写入采样或事件分区。
