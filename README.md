# DataSilo

| 组件 | 源码 |
| --- | --- |
| Go 网关、监控网页和设备管理 | [collector_gateway](outputs/collector_gateway/README.md) |
| Android App | [collector_android](outputs/collector_android/) |
| ESP32-C3 固件与 PMS5003T 接线 | [esp32c3_collector](outputs/esp32c3_collector/README.md) |

本地生成的 Windows x64、Linux x64、Linux ARM64、Android APK 和 ESP 固件发行包放在 `outputs/`。

## 当前网关

网关运行在 `jzen@192.168.0.99` 的 systemd 用户服务 `collector-gateway.service`。Android App 在同一局域网可发现原有配对，HTTPS 接口使用 8792 端口。

同一网段的电脑和手机可打开[局域网监控页](https://192.168.0.99:8791/)，输入 App 只读令牌后查看实时和历史读数。首次访问请核对网关的自签名证书。只读令牌可在设备管理的「App 接入」中创建。

访问[设备管理](http://127.0.0.1:8791/admin/)时，先在电脑上运行以下 SSH 命令并保持终端打开。

```powershell
ssh -o ExitOnForwardFailure=yes -N -L 127.0.0.1:8791:127.0.0.1:8791 jzen@192.168.0.99
```

## 数据位置

- Linux 运行数据在 `~/.local/share/collector-gateway`。每日备份在 `~/.local/state/collector-gateway/backups`。
- Windows 切换时的数据快照和备份保存在 [work](work/)。Windows 网关的登录启动任务已停用。
