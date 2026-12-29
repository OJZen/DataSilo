# 采集网关

一个带本机网页的 Go 后台服务，实时读取 ESP32 采集器、用 SQLite 保存历史，并为 Android App 提供版本化只读 API。

## 启动和访问

Windows 解压发行包后在终端启动。默认只监听本机，两个页面共用同一个服务。

```powershell
.\collector-gateway.exe -listen 127.0.0.1:8791 -app-listen auto:8792 -data .\gateway-data -backup-dir .\gateway-backups
```

Linux x86-64 或 ARM64 解压后运行 `./collector-gateway -listen 127.0.0.1:8791 -app-listen auto:8792 -data ./gateway-data -backup-dir ./gateway-backups`。重新启动时复用同一个数据目录。只运行一个持有该网关身份的实例。

加上 `-monitor-listen 192.168.0.99:8791` 可让同一网段通过 HTTPS 访问监控页，并用 App 只读令牌查看读数。使用网关网卡的私有 IPv4 地址。首次访问请核对网关的自签名证书。设备管理走回环入口，可从另一台电脑通过 SSH 转发访问。

- 监控前台 `http://127.0.0.1:8791/`
- 设备后台 `http://127.0.0.1:8791/admin/`
- App 接入 `http://127.0.0.1:8791/admin/access`
- OpenAPI `http://127.0.0.1:8791/api/v1/openapi.json`

### 自动启动

Windows 在解压目录执行 `.\install-windows-startup.ps1`，为当前用户注册登录后启动的任务。数据和备份目录默认为解压目录内的 `gateway-data` 和 `gateway-backups`，迁移现有网关时可用 `-DataDirectory` 和 `-BackupDirectory` 指定路径。可以在任务计划程序启动或移除 `ESP Collector Gateway 8791`。

Linux 包内含 systemd 用户服务。把可执行文件安装到 `~/.local/bin/collector-gateway`、服务文件放到 `~/.config/systemd/user/collector-gateway.service`，再执行 `systemctl --user enable --now collector-gateway.service`。服务默认使用 `~/.local/share/collector-gateway` 保存运行数据、`~/.local/state/collector-gateway/backups` 保存备份，迁移已有数据时先确认单位文件里的路径。

### 添加采集器

先用 Android App 给 ESP32-C3 配置 Wi-Fi，再到网关的「设备管理 → 添加采集器 → Wi-Fi / 局域网」发现设备，并粘贴 App 提供的采集器连接码。网关通过局域网 HTTPS 读取 PMS5003T 数据。

旧版串口采集器仍可从「旧版 USB」接入。串口由网关进程独占，Linux 上需给运行服务的账号相应设备权限。SQLite 默认保留最近 7 天数据。

### 对时与设备日志

支持对时的采集器首次联通或重启时，网关用本机 UTC 时钟为设备对时，此后每 15 分钟再对一次。设备用 UTC 和开机秒数记录事件与采样。尚未对时的事件会显示为「校时前」，可用启动编号和开机秒数排序。Wi-Fi 采集器的实时轮询独立于历史补传和诊断读取。

升级时先更新网关，再更新 USB 采集器。采集器重新接入后，网关分批读取新固件保存在 Flash 的历史样本。实时和补传数据使用同一记录编号去重。无法推算 UTC 的历史样本保留在 SQLite 的 `untimed_samples` 表中，设备日志接口可查看数量。旧格式 Flash 记录可用采集端的导出工具读取。

监测页的「采集记录」显示最近 24 小时内的有效时段、缺口与补传。统计从窗口起点和已保存的首条样本中较晚的时间开始。每个 10 秒时段有一条有效样本就计入覆盖。有数据时段的 PM2.5 均值按每个时段先取均值再平均。补传条数仅记录本版网关实际补写的新样本。两条有效样本之间相隔至少 10 秒时显示采样缺口。

PM1.0、PM2.5、PM10 三项有效读数连续为零至少 10 分钟时显示报零提示。展开「检查采集和缺口」可核对最近的 PMS5003T UART 帧校验、错误码和原始颗粒计数。读数停更后保留上次有效值和采样时间。

在「设备管理 → 设备日志」查看对时状态以及设备最近 64 条事件。网关每 30 秒读取一次新事件，并把最近一次成功读取的批次和确认对时的时间缓存到 SQLite。设备自己的独立 Flash 日志也会跨重启保留。Wi-Fi 配网码和密码只用于配网，事件记录保存事件类型和故障码。

网页和 App 的「异常记录」显示连续离线 2 分钟、传感器停更 1 分钟、三项颗粒物连续报零 10 分钟的事件。每次异常持续期间保留同一条记录，恢复后填上恢复时间。主动停用时以停用结束。报零提示供检查采集链路使用。

监控总览的当前读数和最近采样以绿、黄、红标记参考范围，颗粒物对照的是 24 小时均值的阈值，温湿度使用舒适提示。趋势图以 PM1.0、PM2.5 的 0–50 µg/m³、PM10 的 0–100 µg/m³、温度的 15–30 °C、湿度的 0–100 %RH 为默认纵轴范围，越界时自动扩展。

采集器接入同一局域网后，在「设备管理 → 添加采集器」发现设备并粘贴 App 的采集器连接码。网关验证 HTTPS 公钥指纹和设备 ID 后请求绑定。ESP 在 NVS 中保存第一个网关的归属，换网关时可从经过认证的 BLE 配网入口解除绑定。设备列表里的「切换到 Wi-Fi」可将原 USB 采集器迁移到局域网，接续原有历史。

### App 接入

在网关本机打开「App 接入」创建可撤销的只读令牌。完整值只会返回一次，网关仅存 SHA-256 摘要。管理页面和写操作限网关本机。

Android App 可直接扫描网关生成的连接二维码。`-app-listen auto:8792` 启用独立的 IPv4 HTTPS 只读接口，并跟随局域网地址变化。如需只监听某个 IP，可用 `-app-listen 192.168.0.108:8792`。手机和网关接入同一局域网后，在「App 接入」创建连接，再用 App 扫码或粘贴连接码。网关地址变化时，App 通过 UDP 45128 找到候选地址，确认 HTTPS 公钥跟已有配对相同后继续连接。原网关的数据目录中保留着这个公钥对应的私钥。使用主机防火墙时，在本地网络放行 App HTTPS 的 TCP 端口和发现使用的 UDP 45128。

在手机的「采集器 → 添加采集器」完成 BLE 配网后，选择「继续绑定网关」。网关本机在「App 接入」找到对应的令牌并点「授权添加」。App 输入一次性授权码、名称和位置后，就能绑定并等待首条有效读数。授权码 10 分钟内有效，只允许指定令牌添加一台设备。

跨设备部署时，给网关配置客户端信任且包含所用局域网名称或 IP 的证书。在启动时使用 `-listen 0.0.0.0:8791 -tls-cert gateway.crt -tls-key gateway.key`，然后由 App 经 HTTPS 发送 `Authorization: Bearer <令牌>`。证书和私钥保存在设备上，数据目录仅授予运行服务所需的账号访问。

最小接口如下。

- `GET /api/v1/overview` 返回在线数量、已添加设备与最新样本
- `GET /api/v1/devices/{id}` 返回单个采集器和传感器状态
- `GET /api/v1/devices/{id}/samples?range=15m&metric=pm25&sensor=uart1` 返回时间桶平均值与最近的原始记录
- `GET /api/v1/devices/{id}/collection?sensor=uart1` 返回读数鲜度、UART 自检、近 24 小时覆盖率、采样缺口与补传结果
- `GET /api/v1/references` 返回与网页共用的参考区间，供 App 绘制相同色阶
- `GET /api/v1/alerts` 返回当前异常及最近的恢复记录

### 网关备份与迁移

在本机「设备管理 → 下载备份」保存 ZIP。网关运行期间可以备份，包里包含 SQLite 一致快照、采集器绑定、历史与诊断、App 令牌记录和接入证书私钥。备份文件应放在只有管理员能读取的目录。

配置 `-backup-dir` 后，网关启动时会检查备份，之后每 24 小时创建一份并保留最近七份自动备份。备份失败会在 15 分钟后重试。设备管理页显示最近一次成功时间和备份错误。

也可以在终端备份和恢复。下面是 Windows 命令。Linux 把程序改成 `./collector-gateway` 并使用 `/` 分隔路径。

```powershell
.\collector-gateway.exe -data .\gateway-data -backup .\gateway-backup.zip
.\collector-gateway.exe -data .\gateway-restored -restore .\gateway-backup.zip
.\collector-gateway.exe -data .\gateway-restored -listen 127.0.0.1:8791 -app-listen auto:8792
```

恢复后的目录须为新目录，恢复命令会校验备份。迁移时先停止原网关，再运行最后一条命令启动恢复后的实例。旧 App 配对可以继续使用，ESP 会按恢复的游标补传。验证手机读数与网页历史后即可完成切换。

### ESP 局域网协议

读取 `GET https://<设备地址>/v1/snapshot`，使用设备上配置的 HTTPS 证书和读取令牌。网关在传送令牌前校验设备证书中公钥的 SPKI SHA-256 指纹。响应契约如下。

```json
{
  "v": 1,
  "device_id": "esp-collect-01",
  "board": "ESP32-C3",
  "firmware": "0.2.0",
  "boot_id": "8c16add1",
  "wifi": { "rssi_dbm": -58 },
  "sensors": [{
    "id": "uart1",
    "model": "PMS5003T",
    "status": "online",
    "sample": {
      "seq": 42,
      "age_ms": 1200,
      "values": { "pm1": 18, "pm25": 25, "pm10": 30, "temperature": 26.5, "humidity": 69.8 }
    }
  }]
}
```

同一启动周期内，同一传感器的 `seq` 递增。网关按设备、传感器、启动 ID 和序号去重。时间戳由网关收到快照的时间减去 `age_ms` 得出。预热或无有效读数时省略 `sample`，设备仍可以汇报传感器型号和状态。mDNS TXT 公布 `id`，SRV 公布 HTTPS 端口。证书指纹和读取令牌从采集器的可信设置通道取得。

0.4 固件在 UDP 45127 回应局域网发现，并在 HTTPS 443 接收已验证身份的网关请求。绑定使用 `POST /v1/claim`，同时校验采集器连接码、采集器 ID 和网关持久身份。绑定后的网关通过 `/v1/snapshot` 获取状态，`/v1/history` 按 Flash 游标补读样本，`/v1/time` 对时，`/v1/diagnostics` 读取日志和 UART 自检。旧版 mDNS 快照仍可读取。App 通过网关读取监测数据。

## 从源码构建

使用 Go 1.24 或更新版本，在工程目录执行 `go build -trimpath -o collector-gateway .`。静态网页嵌在可执行文件中，SQLite 使用纯 Go 驱动，Windows 和 Linux 无需额外安装数据库服务。
