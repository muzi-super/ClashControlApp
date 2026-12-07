# ClashControl

局域网 Clash / mihomo 多设备批量管理工具，Windows 桌面 GUI 版。

一个 /24 网段里跑着几十台装了 Clash 的机器时，逐台开浏览器登 `:9097/ui` 改模式、换节点、推订阅是件很耗时间的事。这个工具的做法是：扫描网段 → 列出所有在线内核 → 在一张表里看全量状态 → 选中任意设备（或全选）批量下发。

---

## 关于本项目的分工

这一点写清楚，方便看代码的人知道哪些是「设计」、哪些是「界面」：

| 层次 | 文件 | 作者 | 职责 |
|---|---|---|---|
| **核心能力层** | `getOnlineIP/getIP.go` | 项目作者 | 自动识别本机所在 /24 网段，并发探测 254 个地址的 `:9097` 端口，返回按数值排序的在线 IP 列表 |
| **核心能力层** | `ClashControlMethod/ClashMethod.go` | 项目作者 | 对 mihomo 外部控制 API 的完整封装：版本、模式、代理组、节点切换、流量、日志、订阅下载与下发 |
| **GUI 层** | `ui.go`、`worker.go`、`main.go` | **AI 生成** | 基于上面两层已有能力做的桌面界面与并发调度：Gio 立即模式布局、后台任务状态机、结果聚合 |

也就是说：**网络探测与 API 封装是项目作者原创的核心逻辑，AI 的工作是把它们接到一个可操作的图形界面上**。

GUI 层遵循两条硬约束：不改动核心层的函数签名与行为；所有耗时操作都走 worker goroutine，界面线程永不做网络 IO。

---

## 功能

### 设备发现与状态一览

- 自动取本机对外网卡的 IP，推导 `/24` 网段，并发 TCP 探测 254 个地址的 `:9097`
- 一张表看全量设备：`IP 地址 | 版本 | 模式 | 上传↑ | 下载↓ | 总`，流量单位统一 MB 写在列名上，数值列固定宽度不错位
- 扫描完成后自动补一轮「版本 / 模式」，不用手动点

### 单设备详情与操作

选中一台设备后，右侧展开详情：

- 状态标签（正常 / 有错误，出错时下方直接显示最近一条错误原因）
- 版本、模式、代理组三列基本信息
- 流量表：累计上传 / 下载 / 总（MB）+ 实时速率（KB/s 自适应）
- 一键切模式：`rule` / `global` / `direct`
- 代理组列表（超过 4 组自动折叠成下拉），点进去看该组下所有节点，点节点即切换
- 再次点击已选中的设备行可取消选中，回到「批量操作」状态

### 批量操作

未选中任何设备时，工具栏与订阅行的操作作用于**扫描结果中的全部设备**：

| 按钮 | 作用 |
|---|---|
| 扫描设备 | 重新探测网段 |
| 查版本/模式 | 批量拉取 `GET /version` + `GET /configs` |
| 刷新流量 | 批量拉取 `/traffic` 流式快照 |
| 取日志(N) | 逐台拉取最新 N 条内核日志到运行日志区 |
| 批量推送 | 下载订阅一次，应用到全部在线设备 |
| 推送选中 | 同上，只发到选中设备 |
| 删除订阅 | 向设备下发空配置（`proxies: []`），清空当前代理 |

### 底部运行日志

所有后台任务的过程与错误都汇聚到日志区（带时间戳、保留最近 30 条）。某台设备失败会明确写出 IP 和原因，不影响其他设备的执行。

---

## 重要限制

这几点不写在界面上容易误判，代码里也有对应注释（`ClashMethod.go` 的 `ApplyConfig`、`ui.go` 的 `layoutNotice`）：

1. **推送 / 删除订阅只改内核运行态，不写磁盘。**
   mihomo 的 `PUT /configs` 内部只做 `ParseWithBytes` → `ApplyConfig`，改的是内存中的运行配置。因此：
   - 内核重启后按 `-f` 指定的配置文件重新加载，推送内容全部丢失；
   - 设备若由 Clash Verge / FlClash / ClashN 等带界面的客户端托管，客户端在启动、切换配置、更新订阅、重载时会用自己的 profile 再次调用该接口，**把你推的内容整份覆盖**。
   需要持久化请改设备本地的订阅，而不是用这个按钮。

2. **只支持 IPv4 的 `/24` 网段。**
   网段由本机 IP 拼 `/24` 得到，跨网段、非 /24、IPv6 环境都不覆盖。

3. **`CLASH_SECRET` 必须与设备内核的 `secret` 一致。**
   不一致时该设备所有请求返回 401，界面上表现为「有错误」+ `401`。这是每台设备的环境差异，不是工具 bug。

4. **流量数据来自 SSE 流式接口，需要秒级等待。**
   `/traffic` 约每秒推一条，`/logs` 有事件才推。所以两者用独立的 `STREAM_TIMEOUT`，而不是普通请求的 200ms 超时——用 200ms 去等推送必然超时。

---

## 目录结构

```
clashControlApp/
├── main.go                          # 入口：go runGUI() 之后 app.Main() 占住主 goroutine
├── ui.go                            # Gio 界面：布局、状态、事件处理
├── worker.go                        # 后台任务：状态机、并发调度、结果聚合
├── config/
│   └── config.go                    # 配置结构体 + .env / 环境变量解析
├── ClashControlMethod/
│   └── ClashMethod.go               # mihomo 外部控制 API 封装（核心层）
├── getOnlineIP/
│   └── getIP.go                     # 网段扫描（核心层）
├── .env.example                     # 配置模板
├── go.mod
└── LICENSE
```

数据流是单向的：

```
worker goroutine ──workerMsg──▶ msgCh ──▶ drain() ──▶ guiState ──▶ layout() ──▶ 帧
      ▲                                                              │
      └──────────────── startXxx()（按钮点击触发）◀──────────────────┘
```

界面是 Gio 的**立即模式**：状态全部存在 `guiState` 里，每帧重新算一遍外观，不做控件树 diff。所以「刷新界面」不是去改控件属性，而是发一个 `w.Invalidate()` 让下一帧重画。

---

## 配置

程序从**当前工作目录**读取 `.env`。复制模板后填自己的值：

```bash
cp .env.example .env
```

| 变量 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `CLASH_PORT` | int | `9097`（tag `envDefault`） | 内核外部控制端口，扫描时探测的也是这个端口，两者必须一致 |
| `CLASH_SECRET` | string | 空 | 内核 `secret`。留空仅在设备确实没设 secret 时成立 |
| `TIMEOUT` | int (ms) | `200` | 普通请求超时：`/version`、`/configs`、`/proxies`、`PUT /configs` |
| `NET_TIMEOUT` | int (ms) | `200` | TCP 连接探测超时，扫描时判断端口是否开放 |
| `STREAM_TIMEOUT` | int (ms) | `0` | 流式接口等待时长；`0` 表示用内置默认（流量 1500ms、日志 3000ms） |

取值优先级（后者依次兜底）：

```
① 进程环境变量   （最高，godotenv 不会覆盖已存在的变量）
② .env 文件
③ envDefault tag（CLASH_PORT 有）
④ 类型零值
```

所以临时调参可以不改文件，直接带环境变量跑：

```bash
# Windows (cmd)
set TIMEOUT=500 && ClashControl.exe
# PowerShell
$env:TIMEOUT=500; .\ClashControl.exe
# Git Bash / Linux
TIMEOUT=500 ./ClashControl.exe
```

---

## 构建

环境要求：Go 1.27.2+（见 `go.mod`）、Windows。**不需要 CGO** —— Gio 的 Windows 后端走 syscall 直调 user32/gdi32。

```bash
# 调试用（保留控制台，能看到 stderr 输出）
go build -o ClashControl.exe .

# 发布用（无控制台窗口 + 去调试信息 + 不泄露本机路径）
go build -trimpath -ldflags="-s -w -H=windowsgui" -o dist/ClashControl.exe .
```

| 参数 | 作用 |
|---|---|
| `-H=windowsgui` | 把 PE 子系统设为 GUI，双击不再弹黑色控制台 |
| `-s -w` | 去掉符号表与 DWARF 调试信息，显著减小体积 |
| `-trimpath` | 编译进二进制的路径写成模块相对路径，不带本机绝对路径 |

三条参数齐全时产物约 **12 MB**（纯 Go + GUI 框架，无外部运行时依赖，拷走即用）。

分发时 `.env` 要和 exe 放同一目录：

```
dist/
├── ClashControl.exe
└── .env
```

因为读取的是**进程当前工作目录**下的 `.env`，不是 exe 所在目录。双击运行时两者恰好一致；用快捷方式启动且「起始位置」指到别处就会读不到，`CLASH_SECRET` 变空，全设备 401。

---

## 使用流程

1. 把 `.env` 里的 `CLASH_SECRET` 改成设备内核的 `secret`（多设备 secret 一致时只需填一次）
2. 启动程序 → 点「扫描设备」，等待表格填充
3. 点任意一行查看详情，右侧即可切模式、换节点
4. 需要批量改配置：确认当前未选中设备 → 填订阅地址 → 「批量推送」
5. 底部日志区会逐台报告结果，失败项带 IP 与原因

---

## 依赖

| 模块 | 用途 |
|---|---|
| `gioui.org` v0.10.3 | 立即模式 GUI 框架（单一二进制，无外部运行时） |
| `github.com/caarlos0/env/v11` | 结构体 tag 驱动的环境变量解析 |
| `github.com/joho/godotenv` | 读取 `.env` 到进程环境 |

---

## License

[MIT](LICENSE)
