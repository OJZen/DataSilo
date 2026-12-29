# DataSilo · 空气监测三端原型 V39

**给实现 Agent：** 在 DataSilo 仓库根目录读取并执行 [PROMPT.md](PROMPT.md)。这里是原型快照，不是要部署的应用。按下面的索引打开 PNG，再查源文件里的状态和交互。只看主界面会漏掉故障与恢复路径。

| 平台 | 画板 | 设计尺寸 | 主要组件 |
| --- | ---: | --- | --- |
| Web | 2 | 1360 × 940，响应式 | [Main](source/project/Main.dc.html) · [Hub](source/project/Hub.dc.html) |
| Android | 12 | 390 × 844，逻辑画布 | [Monitor](source/project/Monitor.dc.html) |
| ESP | 9 | 400 × 300，黑白红 | [Ink](source/project/Ink.dc.html) |

## 01　Web

| 画板 | 实现时重点检查 |
| --- | --- |
| [01　监测总览](web/01-Main.png) | 只读视图、空间切换、指标、时间范围、对比和缺样断线 |
| [02　本机管理](web/02-Hub.png) | 搜索与状态筛选、设备日志、添加、App 接入、授权、备份 |

## 02　Android

| 画板 | 实现时重点检查 |
| --- | --- |
| [01　随身监测](android/01-Monitor.png) | 房间切换、趋势联动、明暗模式 |
| [02　采集器](android/02-Spaces.png) | 网关权限、设备列表、扫码添加 |
| [03　异常记录](android/03-Alerts.png) | 进行中与已恢复、筛选、排查 |
| [04　扫码配网](android/04-Join.png) | 扫码、2.4 GHz Wi-Fi、授权、绑定、首条读数 |
| [05　离线缺样](android/05-Offline.png) | 保留上次采样；近 15 分钟无数据时可切至近 1 小时 |
| [06　设备详情](android/06-Details.png) | 重命名、补传、覆盖率、信号、固件和异常记录 |
| [07　首次连接](android/07-Welcome.png) | 扫网关码、网络不可达、空设备列表 |
| [08　绑定成功](android/08-Added.png) | 深色模式；验证新设备可在列表和监测页回查 |
| [09　待绑定](android/09-Pending.png) | 继续、移除与新增独立，待办不拦截新扫码 |
| [10　历史补传](android/10-Backfill.png) | 重连、补传中、部分缺失、重试、完成 |
| [11　网关与授权](android/11-Access.png) | 网关离线与授权撤销走不同恢复路径 |
| [12　相机权限](android/12-Camera.png) | 授权后重试或切换手动配网 |

## 03　ESP 墨水屏

| 画板 | 实现时重点检查 |
| --- | --- |
| [01　概览](esp/01-Ink.png) | 主次读数、采样日期和时间，不设常驻底栏 |
| [02　大字](esp/02-Far.png) | PM2.5 大数字正下方小字横排温度、湿度；右侧为指标、单位和山景 |
| [03　趋势](esp/03-History.png) | 一小时 12 个五分钟均值；历史空心、最新实心、缺样留空 |
| [04　设备信息](esp/04-Device.png) | 设备码、Wi-Fi、绑定、固件、10 分钟刷屏间隔、长按说明 |
| [05　临时配网](esp/05-Provision.png) | 手机查看进度，临时会话 10 分钟有效 |
| [06　采样中断](esp/06-Stale.png) | 区分检查时刻与上次有效读数时刻 |
| [07　断网采样](esp/07-Local.png) | 断网后本机继续采样，读数可能比网关更新 |
| [08　传感器预热](esp/08-Warm.png) | 无有效值不报零，首条读数触发更新 |
| [09　配网过期](esp/09-Expired.png) | 移除失效二维码，右键重开 |

## 文件与使用边界

- [manifest.json](manifest.json) 列出每张图、原始尺寸、画板源文件、实际组件、入口状态和 SHA-256。清单中的相对路径以本目录为基准。`assets` 将原型的 `/_blob/...` 地址映射到 `source/assets/` 中的本地素材。只保留了当前版本实际引用的素材。
- `source/project/` 保存了 V39 原始 [canvas.json](source/project/canvas.json) 与 23 个 `.dc.html` 文件。内容与画布版本一致，保留原始引用。`dc-import` 是对主组件的复用，短文件并非空页面。请查看 `entry` 及主组件的 `renderVals()`、条件视图、状态和回调。
- 这些是 Design 组件源文件，不是独立网页。编辑器内置的 `support.js` 和字体运行环境不在快照内；直接双击 `.dc.html` 不能还原交互。用 PNG 查看外观，不要将这套运行时或模板直接集成到产品。
- PNG 由画布实际预览的 JPEG 转存，不是原生无损导出。Web 预览为 1280 × 886，按 1360 × 940 设计画布和源码样式还原；Android、ESP 图像尺寸与画布一致。不要以 JPEG 边缘、抗锯齿或压缩色作三色屏像素标准。
- `demo-*-qr.svg`、房间数据、IP、时刻与连接结果只为示意。不要把示意码、固定值、演示按钮、调试状态或伪造的成功反馈带入生产。
