// 本文件是后台任务层（worker）：所有「跟设备通信」的活都在这里干。
//
// # 为什么把网络请求单独放一个文件
//
// 界面层（ui.go）跑在事件循环那个 goroutine 里，它一旦被网络请求卡住，
// 窗口就立刻「未响应」。所以这里的每个任务都是「先由 UI 侧 startXxx() 起一个
// 新 goroutine，再由这个 goroutine 干活」，干完把结果用 s.send() 发回 UI。
//
// # 一条铁律
//
//	worker goroutine 只允许做两件事：s.send(...) 发消息、s.w.Invalidate() 请求重绘。
//	绝不允许直接改 guiState 的任何字段 —— 那就是数据竞争（go build -race 会报）。
//
// 想改界面状态？把数据装进 workerMsg 发回来，由 UI 线程在 apply() 里统一改。
// 这就是「消息传递代替共享内存」的 Go 惯用法。
package main

import (
	"fmt"         // 日志与状态文本格式化
	"strings"     // strings.Join：把多个错误拼成一行
	"sync"        // sync.WaitGroup：等一批并发任务全部结束
	"sync/atomic" // atomic.Int32：并发累加成功/失败计数（普通 int 会竞争）

	"clashControlApp/ClashControlMethod" // Clash API 封装：版本、模式、流量、代理组、切节点、下发配置
	"clashControlApp/config"             // 运行时配置：控制端口、secret、超时
	"clashControlApp/getOnlineIP"        // 网段扫描：找出开放 9097 端口的设备
)

// emptyConfig 最小可用空配置，用于「删除订阅」。
//
// 原理：Clash 的外部控制 API 没有「删除订阅」这个动作 —— 订阅本质上就是一份配置，
// 所以把节点清空、只留直连规则再 PUT /configs，效果就等同于删除了订阅。
//
// 这份 YAML 里的每一项都是必需的：
//
//	mixed-port    混合端口，不留着的话内核可能没监听端口，后续全都连不上
//	allow-lan     false：不对外提供代理，删订阅后不该还留着局域网代理能力
//	mode          rule：规则模式（配合下面的 MATCH,DIRECT 就是全部直连）
//	proxies: []   节点清空 —— 这才是「删除订阅」的实质
//	proxy-groups  Clash 要求至少有一个选择组，否则配置校验不过
//	rules         必须有一条 MATCH 兜底，否则流量无处可去
//
// 注意：这只是「临时清空内核里的节点」，不写设备的配置文件。
// 内核重启或客户端重新加载配置后，节点会按它自己的 profile 恢复回来。
const emptyConfig = `mixed-port: 7890
allow-lan: false
mode: rule
log-level: info
proxies: []
proxy-groups:
  - name: PROXY
    type: select
    proxies:
      - DIRECT
rules:
  - MATCH,DIRECT
`

// taskOp 标记一次后台任务的类型。
//
// 作用：UI 侧只认 taskOp，不用为每个按钮单独维护一套 channel / 回调；
// 任务结束时用同一个值清掉 busy 标记即可。
//
// 全局只允许一个任务在跑（见 begin），所以一个 taskOp 字段就够描述整个状态机。
// 这样做的好处是「不会有两个任务同时改同一批设备数据」，
// 代价是连续点两个按钮时第二个要等 —— 但界面上的「正在执行：xxx」能解释这件事。
//
// 命名说明：不能叫 op —— 那会和 gioui.org/op 这个包名冲突
// （同一个文件里既有类型 op 又有 import "gioui.org/op" 会编译报错）。
type taskOp int

const (
	opNone    taskOp = iota // 空闲（busy 的默认值）
	opScan                  // 扫描网段
	opInfo                  // 版本 + 模式
	opTraffic               // 流量
	opLogs                  // 日志
	opPushAll               // 批量推送订阅
	opPushOne               // 单台推送订阅
	opDelete                // 删除订阅（下发空配置）
	opDetail                // 选中设备后加载详情（版本+模式+流量）
	opGroups                // 列代理选择组
	opNodes                 // 列某组下的节点
	opSwitch                // 切换节点
	opSetMode               // 切换模式
)

// String 让状态栏能直接显示「正在执行：xxx」。
//
// 实现 taskOp 的 String() 之后，fmt 系列函数（%s / %v）会自动调用它，
// 所以 s.log("「%s」还没结束", s.busy) 这种写法不用手动翻译枚举。
// 没匹配到任何 case 时返回「空闲」—— 包含 opNone 自己。
func (o taskOp) String() string {
	switch o {
	case opScan:
		return "扫描设备"
	case opInfo:
		return "查询版本/模式"
	case opTraffic:
		return "刷新流量"
	case opLogs:
		return "获取日志"
	case opPushAll:
		return "批量推送"
	case opPushOne:
		return "推送选中"
	case opDelete:
		return "删除订阅"
	case opDetail:
		return "加载详情"
	case opGroups:
		return "加载代理组"
	case opNodes:
		return "加载节点"
	case opSwitch:
		return "切换节点"
	case opSetMode:
		return "切换模式"
	default:
		return "空闲"
	}
}

// deviceUpdate 一台设备刷新后的数据。
//
// 作用：纯数据结构（不含任何 widget），可以安全地跨 goroutine 传递。
// 这一点很关键 —— 只有「不含 widget 的纯数据」才能在 channel 里传，
// 因为 widget 内部有状态、会被 UI 线程读写，跨 goroutine 传就是竞争。
//
// 字段设计：
//
//	Version/Mode  空串表示「这次没查到」或「没查过」，不区分（merge 会跳过空值）
//	Traffic       原始流量结构（UpTotal/DownTotal 是累计字节，Up/Down 是实时速率）
//	HasTraffic    单独的布尔位：区分「没查过」和「查过但流量确实是 0」
//	Err           这台设备的错误摘要（多个错误用 "; " 拼起来），空串表示正常
type deviceUpdate struct {
	Version    string
	Mode       string
	Traffic    ClashControlMethod.Traffic
	HasTraffic bool
	Err        string
}

// merge 把新数据并入已有数据，只覆盖「有值」的字段。
//
// 参数：n —— 刚收到的一份新数据（可能只填了部分字段）。
//
// 原理：分批刷新时，不同任务只填自己关心的字段
// （刷新流量只填 Traffic，查版本只填 Version），
// 如果直接整体赋值，会把上一次查到的版本清空 —— 界面上就会「刷个流量丢版本」。
// 所以按字段判断：空值 / false 视为「这次没说」，保留旧值。
//
// Err 单独说明：这里只在 n.Err != "" 时覆盖。
// 也就是说「有错误」会被记住直到下一次成功（成功时 n.Err 是空串，不会清掉旧错误）——
// 这是有意的：错误信息对排查更有价值，不该因为一次成功刷新就消失。
// 想清掉的话点「刷新」重走 workDetail，它会重建一份新的 deviceUpdate（Err 为空）。
func (d *deviceUpdate) merge(n *deviceUpdate) {
	if n.Version != "" {
		d.Version = n.Version
	}
	if n.Mode != "" {
		d.Mode = n.Mode
	}
	// 用 HasTraffic 而不是 Traffic != 零值：流量全 0 是合法状态
	if n.HasTraffic {
		d.Traffic, d.HasTraffic = n.Traffic, true
	}
	if n.Err != "" {
		d.Err = n.Err
	}
}

// workerMsg 是 worker → UI 的单条消息。
//
// 原理：channel 里只放纯数据，UI 线程收到后自己合并进 guiState；
// 绝不让 worker 直接改 guiState 的字段（那是数据竞争）。
//
// 字段是「按需填」的，一条消息通常只用到其中两三个：
//
//	op/ip/upd   —— 某台设备的数据更新
//	ips         —— 扫描结果（整份设备列表）
//	groups      —— 代理组名单（整份）
//	nodes       —— 节点名单（整份）
//	text        —— 一行日志文本（发日志最常用的方式）
//	done        —— 这个任务是否结束（UI 收到后清 busy 并接力下一件事）
//	err         —— 任务级错误（和 upd.Err 不同：这是「这个任务失败了」而不是「这台设备失败了」）
type workerMsg struct {
	op     taskOp
	ip     string
	upd    *deviceUpdate
	ips    []string
	groups []string
	nodes  []string
	text   string
	done   bool
	err    error
}

// newController 统一构造 Clash 控制器，避免到处重复 host/port/secret 的组合。
//
// 参数：ip —— 目标设备的 IP。
// 返回值：已经配好端口与 secret 的控制器。
//
// 为什么每次都新建而不复用：控制器内部持有自己的 http.Client（还带限流用的令牌桶），
// 复用会让不同设备的请求共享同一份限流额度，满速时反而互相拖慢。
// 新建的开销很小（几个字段赋值），而 net/http 的 Transport 在包层是共享的，
// 连接池不会因此丢。
func newController(ip string) *ClashControlMethod.ClashController {
	return ClashControlMethod.NewClashController(ip, config.LocalConfig.ClashPort, config.LocalConfig.ClashSecret)
}

// parallelEach 以固定并发度处理一批 IP，函数返回时保证全部完成。
//
// 参数：
//
//	ips —— 要处理的 IP 列表
//	fn  —— 对单个 IP 要做的事（内部自己负责发消息回 UI）
//
// 原理：254 个 IP 各开一个 goroutine 虽然可行，但每个都要建立 TCP 连接，
// 并发太高会打满本机可用端口（Windows 动态端口默认只有 1.6 万个，
// 反复连不同地址还会进入 TIME_WAIT）、也容易被对端限流。
// 这里用「带缓冲 channel 当信号量」，把同时在跑的任务限制在 16 个。
//
// 信号量的经典写法（这个顺序不能改）：
//
//	先 sem <- struct{}{}  「占一个名额」—— 名额满了就阻塞在这里，形成背压；
//	再 go func(){ defer <-sem; ... }()  「干完释放名额」。
//
// 注意 sem <- 写在 go 之前：如果写在 goroutine 内部，就会先起 254 个 goroutine
// 再让它们抢名额，虽然也能限流，但瞬间创建大量 goroutine 没有意义，
// 而且主 goroutine 会先跑到 wg.Wait()，看起来像「没限流」。
func parallelEach(ips []string, fn func(ip string)) {
	const limit = 16
	sem := make(chan struct{}, limit) // 缓冲大小 = 并发上限
	var wg sync.WaitGroup

	for _, ip := range ips {
		wg.Add(1)         // 先登记，再起 goroutine
		sem <- struct{}{} // 拿不到名额就在这里等，形成背压
		go func(ip string) {
			defer wg.Done()          // 结束时计数 -1（defer 保证 panic 时也会减）
			defer func() { <-sem }() // 结束时释放名额（defer 顺序：后注册的先执行，所以先释放名额再 Done）
			fn(ip)
		}(ip) // 用参数传 ip，避免闭包捕获循环变量的经典陷阱
	}
	wg.Wait() // 等所有 IP 处理完再返回，调用方据此发 done 消息
}

// send 把消息推给 UI 线程，并请求重绘。
//
// 参数：m —— 要发回 UI 的一条消息。
//
// 作用：worker 唯一允许触碰 UI 的地方就是这两个动作（发消息 + Invalidate）。
//
// 两个动作的分工：
//
//	s.msgCh <- m      把数据交出去（真正的状态变更由 UI 线程做）
//	s.w.Invalidate()  告诉 Gio「有新东西了，尽快再来一帧」
//
// 为什么两个都要：只发消息不 Invalidate，界面要等到下一次用户操作才刷新
// （因为 Gio 平时不空转，没有事件就不画帧）；只 Invalidate 不发消息，则画出来的是旧数据。
//
// msgCh 是带缓冲的（512），所以这里一般不会阻塞；
// 即使真的满了，阻塞的也只是这个 worker goroutine，UI 线程仍然在转，界面不会假死。
func (s *guiState) send(m workerMsg) {
	s.msgCh <- m
	s.w.Invalidate() // 线程安全：Gio 内部用锁保护，随时可以从任意 goroutine 调
}

// begin 抢占任务槽，返回是否抢到。
//
// 参数：o —— 想执行的任务类型。
// 返回值：true 表示抢到（可以起 goroutine 干活）；false 表示已有任务在跑。
//
// 作用：同一时刻只允许一个后台任务，避免连点造成多批数据互相覆盖
// （比如两轮流量刷新交错回来，界面上会出现一半新一半旧的数字）。
//
// 设计取舍：这里直接拒绝而不是排队。
// 排队的话用户连点五次就要等五轮，体验更差；
// 拒绝并把原因写进日志（「「刷新流量」还没结束，稍等一下」）更清楚。
// 唯一的例外是「点设备加载详情」：那个场景有 pendingDetail 做单条排队（见 handleClicks）。
func (s *guiState) begin(o taskOp) bool {
	if s.busy != opNone {
		// 用 %s 而不是 %v：taskOp 实现了 String()，会打印成中文
		s.log("「%s」还没结束，稍等一下", s.busy)
		return false
	}
	s.busy = o
	return true
}

// ---------------- 各个任务的具体实现 ----------------

// workScan 扫描本机 /24 网段，找出开放控制端口的设备。
//
// 流程：发「开始」日志 → 阻塞扫描（这一步可能要好几秒）→ 发结果 + done。
// 因为整个函数跑在独立 goroutine 里，这里的阻塞不会影响界面。
//
// 注意 done 只发一次，且必须在最后：UI 收到 done 才会清 busy 并接力下一个任务。
func (s *guiState) workScan() {
	s.send(workerMsg{op: opScan, text: "开始扫描局域网（探测 254 个地址）…"})

	// GetOnlineIP 内部自己并发探测整段，返回按 IP 数值排好序的在线列表。
	ips := getOnlineIP.GetOnlineIP()

	// 注意：GetOnlineIP 在「本机取不到网段」和「一台设备都没扫到」两种情况下
	// 都返回 nil，无法区分。所以这里不报错，只给一句兼顾两种可能的提示，
	// 同时发一个非 nil 的空切片 []string{} 把旧列表清掉。
	// （空切片 vs nil 的区别在 apply 里判 m.ips != nil —— 前者表示「确实结果为空」）
	if len(ips) == 0 {
		s.send(workerMsg{
			op: opScan, ips: []string{}, done: true,
			text: "扫描结束：没有发现开放控制端口的设备（若本机未联网，可能取不到网段）",
		})
		return
	}
	s.send(workerMsg{
		op: opScan, ips: ips, done: true,
		text: fmt.Sprintf("扫描完成，发现 %d 台在线设备", len(ips)),
	})
}

// workInfo 并发查每台设备的版本 + 模式。
//
// 参数：ips —— 要查的设备 IP 列表（可能是全部，也可能是选中的那一台）。
//
// 为什么用 atomic 计数而不是普通 int：parallelEach 里是 16 个 goroutine 同时跑，
// 普通 int 的 ++ 不是原子操作（读-改-写三步），会丢计数，
// 最终「成功 x 台」的数字会不准。atomic.Int32 保证并发安全且无锁开销。
//
// 每台设备查完就立刻 send 一条（而不是等全部查完再一次性发）：
// 列表能一行行「逐步亮起来」，用户不用盯着空白等好几秒。
func (s *guiState) workInfo(ips []string) {
	var bad atomic.Int32 // 失败台数
	parallelEach(ips, func(ip string) {
		upd := &deviceUpdate{}
		var errs []string // 版本和模式可能一个成功一个失败，分别记录
		c := newController(ip)

		if v, err := c.GetVersion(); err != nil {
			errs = append(errs, "版本 "+err.Error())
		} else {
			upd.Version = v.Version
		}
		if m, err := c.GetMode(); err != nil {
			errs = append(errs, "模式 "+err.Error())
		} else {
			upd.Mode = m
		}

		// 多个错误用 "; " 拼成一行，界面上只占一行高度，又不会丢掉信息
		upd.Err = strings.Join(errs, "; ")
		if upd.Err != "" {
			bad.Add(1) // 原子自增
		}
		s.send(workerMsg{op: opInfo, ip: ip, upd: upd})
	})

	// 全部完成后再发 done，同时给出汇总（界面上「25 台成功，1 台失败」就是这句）
	s.send(workerMsg{
		op: opInfo, done: true,
		text: fmt.Sprintf("版本/模式查询完成：%d 台成功，%d 台失败", len(ips)-int(bad.Load()), bad.Load()),
	})
}

// workTraffic 并发刷新每台设备的流量快照。
//
// 参数：ips —— 要刷的设备列表。
//
// 关键点：GetTraffic 读的是 /traffic 这个 SSE 流，只取「第一屏数据」就断开，
// 所以它是「一次快照」而不是持续订阅 —— 每点一次按钮只拿一次瞬时值和累计值。
// 想要实时曲线得改成持续订阅 + 定时刷新界面，那是另一套设计。
func (s *guiState) workTraffic(ips []string) {
	var bad atomic.Int32
	parallelEach(ips, func(ip string) {
		upd := &deviceUpdate{}
		if t, err := newController(ip).GetTraffic(); err != nil {
			upd.Err = err.Error()
			bad.Add(1)
		} else {
			// HasTraffic 必须一起置 true，否则界面会一直显示 "-"（见 trafficCells）
			upd.Traffic, upd.HasTraffic = t, true
		}
		s.send(workerMsg{op: opTraffic, ip: ip, upd: upd})
	})
	s.send(workerMsg{
		op: opTraffic, done: true,
		text: fmt.Sprintf("流量刷新完成：%d 台成功，%d 台失败", len(ips)-int(bad.Load()), bad.Load()),
	})
}

// workLogs 并发拉取日志。
//
// 参数：ips —— 要拉日志的设备；limit —— 每台最多拉多少条。
//
// 原理：/logs 是 SSE 长连接，GetLogs 读到 limit 条或超时就返回，
// 所以每台设备要单独拉一次，不能像 /version 那样并发共享结果。
//
// 为什么不在这里做「去重 / 过滤」：日志的价值在于「原样看到内核说了什么」，
// 过滤放在界面层（倒序显示）就够了，worker 只负责搬运。
func (s *guiState) workLogs(ips []string, limit int) {
	var total atomic.Int32
	parallelEach(ips, func(ip string) {
		entries, err := newController(ip).GetLogs(limit)
		if err != nil {
			s.send(workerMsg{op: opLogs, ip: ip, text: fmt.Sprintf("%s 取日志失败: %v", ip, err)})
			return // 注意这里只是跳过这台设备，其他设备继续（parallelEach 的 fn 里 return 不影响别人）
		}
		if len(entries) == 0 {
			// 空结果是「正常现象」不是错误，得说清楚，否则用户会以为工具坏了
			s.send(workerMsg{op: opLogs, ip: ip,
				text: fmt.Sprintf("%s 没有新日志（/logs 只在有请求经过时才推送，设备空闲时为空）", ip)})
			return
		}
		for _, e := range entries {
			total.Add(1)
			// 一条日志一条消息：界面按到达顺序逐行显示，读起来像 tail -f
			s.send(workerMsg{op: opLogs, ip: ip, text: formatLogEntry(ip, e)})
		}
	})
	s.send(workerMsg{op: opLogs, done: true, text: fmt.Sprintf("日志拉取完成，共 %d 条", total.Load())})
}

// formatLogEntry 把 /logs 返回的一条 map 格式化成一行文本。
//
// 参数：ip —— 日志来自哪台设备（多设备混在一起时必须标出来）；
//
//	entry —— 一条原始日志（Clash 原样返回的 JSON 对象）。
//
// 返回值：形如 "10.10.60.72 [info] 代理连接成功" 的一行。
//
// 原理：GetLogs 返回 []any，元素是 map[string]any（JSON 解出来的通用容器）。
// 直接 fmt 打印是一整坨 map（map[payload:xxx type:info]），没法看，
// 这里抽出 type（日志级别）和 payload（正文）两个关键字段。
//
// 用「逗号-ok」类型断言而不是直接 m["type"].(string)：
// 直接断言在字段缺失时会 panic，而日志字段偶尔确实可能缺。
func formatLogEntry(ip string, entry any) string {
	m, ok := entry.(map[string]any)
	if !ok {
		// 结构不认识就原样打印，至少不丢信息
		return fmt.Sprintf("%s | %v", ip, entry)
	}
	level, _ := m["type"].(string) // 断言失败时 level 是空串，不 panic
	payload, _ := m["payload"].(string)
	if level == "" {
		level = "log" // 兜底级别名，保证方括号里不会是空的
	}
	return fmt.Sprintf("%s [%s] %s", ip, level, payload)
}

// workPushAll 批量推送：订阅只下载一次，再并发下发到所有设备。
//
// 参数：ips —— 目标设备；subURL —— 订阅地址。
//
// 原理：订阅下载是一次外部网络请求，N 台设备各下一次会浪费流量、
// 也可能被订阅站限流（同一 token 短时间多次请求常被判为滥用）。
// 所以下载一次拿到 YAML 明文，之后每台设备只做 ApplyConfig（纯内网请求）。
//
// 注意「只推送到内核运行态」这件事：ApplyConfig 走的是 PUT /configs，
// 内核只是把它解析成内存里的配置对象，不写任何文件。
// 所以这条日志和界面上的注意事项（layoutNotice）说的是同一件事。
func (s *guiState) workPushAll(ips []string, subURL string) {
	s.send(workerMsg{op: opPushAll, text: "开始下载订阅…（只推送到内核运行态，不写配置文件）"})

	content, err := ClashControlMethod.DownloadSubscription(subURL)
	if err != nil {
		// 用 %w 包裹原始错误：保留错误链，日志里能看到底层原因（超时/DNS/TLS）
		s.send(workerMsg{op: opPushAll, done: true, err: fmt.Errorf("下载订阅失败: %w", err)})
		return
	}
	s.send(workerMsg{op: opPushAll, text: fmt.Sprintf("订阅下载成功（%d 字节），开始下发", len(content))})

	var okCount atomic.Int32
	parallelEach(ips, func(ip string) {
		if err := newController(ip).ApplyConfig(content); err != nil {
			s.send(workerMsg{op: opPushAll, text: fmt.Sprintf("%s 推送失败: %v", ip, err)})
			return
		}
		okCount.Add(1)
		s.send(workerMsg{op: opPushAll, text: fmt.Sprintf("%s 推送成功", ip)})
	})
	s.send(workerMsg{
		op: opPushAll, done: true,
		text: fmt.Sprintf("批量推送结束：成功 %d / %d 台（仅内存生效，内核重启或客户端重载配置后会被覆盖）", okCount.Load(), len(ips)),
	})
}

// workPushOne 单台推送：下载 + 应用一体化。
//
// 参数：ip —— 目标设备；subURL —— 订阅地址。
//
// 和 workPushAll 的区别：只有一台设备，没必要「先下载再分发」这一套，
// 直接调 DownloadAndApplySubscription 一步到位（省一次函数往返，代码也更短）。
func (s *guiState) workPushOne(ip, subURL string) {
	s.send(workerMsg{op: opPushOne, text: "开始下载订阅…"})
	err := newController(ip).DownloadAndApplySubscription(subURL)
	if err != nil {
		s.send(workerMsg{op: opPushOne, done: true, err: fmt.Errorf("%s 推送失败: %w", ip, err)})
		return
	}
	s.send(workerMsg{op: opPushOne, done: true,
		text: fmt.Sprintf("%s 推送成功（仅内存生效，内核重启或客户端重载配置后会被覆盖）", ip)})
}

// workDelete 删除订阅：给每台设备下发 emptyConfig。
//
// 参数：ips —— 目标设备列表。
//
// 本质上是「用一份空配置覆盖当前配置」，所以和推送走的是同一条 API（PUT /configs），
// 区别只在 payload。这也意味着它同样是临时的 —— 见 emptyConfig 的注释。
func (s *guiState) workDelete(ips []string) {
	var okCount atomic.Int32
	parallelEach(ips, func(ip string) {
		if err := newController(ip).ApplyConfig(emptyConfig); err != nil {
			s.send(workerMsg{op: opDelete, text: fmt.Sprintf("%s 删除失败: %v", ip, err)})
			return
		}
		okCount.Add(1)
		s.send(workerMsg{op: opDelete, text: fmt.Sprintf("%s 订阅已删除（节点已临时清空，恢复配置后即还原）", ip)})
	})
	s.send(workerMsg{
		op: opDelete, done: true,
		text: fmt.Sprintf("删除结束：成功 %d / %d 台（只是临时清空内核节点，不修改配置文件）", okCount.Load(), len(ips)),
	})
}

// workDetail 加载单台设备详情：版本 + 模式 + 流量。
//
// 参数：ip —— 目标设备。
//
// 为什么这里不用 parallelEach：只有一台设备、三个请求，
// 而且是顺序依赖同一份 upd（三个结果要合并进同一个设备行），
// 为 3 个请求再开 goroutine 反而是负担。顺序调用的总耗时也就是 3 个请求的往返。
//
// 三个请求各自独立 try：某一个失败不影响其他两个的结果（部分成功也有价值）。
func (s *guiState) workDetail(ip string) {
	c := newController(ip)
	upd := &deviceUpdate{}
	var errs []string

	if v, err := c.GetVersion(); err != nil {
		errs = append(errs, "版本 "+err.Error())
	} else {
		upd.Version = v.Version
	}
	if m, err := c.GetMode(); err != nil {
		errs = append(errs, "模式 "+err.Error())
	} else {
		upd.Mode = m
	}
	if t, err := c.GetTraffic(); err != nil {
		errs = append(errs, "流量 "+err.Error())
	} else {
		upd.Traffic, upd.HasTraffic = t, true
	}
	upd.Err = strings.Join(errs, "; ")

	// 先发数据（界面立刻能显示版本/流量），再发 done（清 busy）。
	// 顺序若反过来，UI 会在 busy 已清的情况下先收到 done，
	// 期间用户点的新任务就可能和这条数据的合并时序错开。
	s.send(workerMsg{op: opDetail, ip: ip, upd: upd})
	s.send(workerMsg{op: opDetail, ip: ip, done: true, text: fmt.Sprintf("%s 详情已更新", ip)})
}

// workGroups 列出可选择节点的代理组（只含 type == Selector 的组）。
//
// 参数：ip —— 目标设备。
//
// 为什么要过滤：Clash 的组有好几种类型 —— select（手动选）、url-test（自动测速）、
// fallback（故障转移）、load-balance（负载均衡）。
// 只有 select 类型的组才「能手动切节点」，其余的类型你选什么它都会自己改回去，
// 所以列表里只放 selector 组，避免用户点了一个切不动的组还以为工具坏了。
func (s *guiState) workGroups(ip string) {
	groups, err := newController(ip).ListSelectorGroups()
	if err != nil {
		s.send(workerMsg{op: opGroups, ip: ip, done: true, err: fmt.Errorf("取代理组失败: %w", err)})
		return
	}
	if len(groups) == 0 {
		// 空结果为 nil 还是空切片无所谓：apply 里 opGroups 分支会重新同步控件数量
		s.send(workerMsg{op: opGroups, ip: ip, done: true, text: ip + " 没有可切换的代理组"})
		return
	}
	s.send(workerMsg{
		op: opGroups, ip: ip, groups: groups, done: true,
		// 把组名全列进日志：界面上的按钮会被截断（最多 8 个字），
		// 日志里能看全名，排查「为什么某个组没出现」时很有用
		text: fmt.Sprintf("%s 代理组: %s", ip, strings.Join(groups, ", ")),
	})
}

// workNodes 列出某个选择器组下的所有节点。
//
// 参数：ip —— 目标设备；group —— 组名（必须是原名，带 emoji 也要原样传）。
//
// 组名要用原名而不是显示名（displayName 处理过的）：内核比对的是原名，
// 传 "微软服务" 过去是找不到 "Ⓜ️ 微软服务" 这个组的。
func (s *guiState) workNodes(ip, group string) {
	nodes, err := listNodes(newController(ip), group)
	if err != nil {
		s.send(workerMsg{op: opNodes, ip: ip, done: true, err: fmt.Errorf("取节点失败: %w", err)})
		return
	}
	s.send(workerMsg{
		op: opNodes, ip: ip, nodes: nodes, done: true,
		text: fmt.Sprintf("%s 组「%s」共 %d 个节点", ip, group, len(nodes)),
	})
}

// workSwitch 把某台设备的某个组切到指定节点。
//
// 参数：ip / group / node —— 全部必须是原名（内核按名字精确匹配）。
//
// 成功后不重新拉一遍 /proxies 来确认：SwitchProxy 返回 nil 就代表内核接受了，
// 界面上 curNode 已经在点击时本地置好了（乐观更新），再拉一遍纯属浪费一次往返。
func (s *guiState) workSwitch(ip, group, node string) {
	if err := newController(ip).SwitchProxy(group, node); err != nil {
		s.send(workerMsg{op: opSwitch, ip: ip, done: true, err: fmt.Errorf("切换失败: %w", err)})
		return
	}
	s.send(workerMsg{op: opSwitch, ip: ip, done: true, text: fmt.Sprintf("%s 已切到 %s / %s", ip, group, node)})
}

// workSetMode 把某台设备的模式切成 mode（rule / global / direct）。
//
// 参数：ip / mode —— 模式名必须是小写的这三个值，内核不认别的写法。
func (s *guiState) workSetMode(ip, mode string) {
	if err := newController(ip).SetMode(mode); err != nil {
		s.send(workerMsg{op: opSetMode, ip: ip, done: true, err: fmt.Errorf("切模式失败: %w", err)})
		return
	}
	// 切完顺手把新模式回填，避免界面显示的还是旧值。
	// 这一步不做的话，模式按钮的高亮要等到下次「刷新」才更新。
	s.send(workerMsg{op: opSetMode, ip: ip, upd: &deviceUpdate{Mode: mode}})
	s.send(workerMsg{op: opSetMode, ip: ip, done: true, text: fmt.Sprintf("%s 模式已切为 %s", ip, mode)})
}

// listNodes 解析 /proxies 的返回，取出某个选择器组下的节点名。
//
// 参数：c —— 已构造好的控制器；group —— 组名（原名）。
// 返回值：节点名切片（保持内核返回的顺序）；出错返回 error。
//
// 原理：Clash 的 /proxies 返回这样的结构
//
//	{"proxies": {"组名": {"type":"Selector", "all":["节点1","节点2"], "now":"节点1"}}}
//
// 组内可选节点放在 all 字段里；正在使用的节点在 now 字段
// （本函数没用 now：界面上的「当前节点」来自点击时本地记录的 curNode，
// 因为读 now 需要额外一次请求且在切节点后会有短暂延迟）。
//
// 这里每一层都做「逗号-ok」断言：JSON 解出来的是 map[string]any，
// 字段名写错或结构变了就直接断言 panic，加 ok 判断可以返回可读的错误。
func listNodes(c *ClashControlMethod.ClashController, group string) ([]string, error) {
	raw, err := c.ListProxies()
	if err != nil {
		return nil, err
	}
	root, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected /proxies response type")
	}
	proxies, ok := root["proxies"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected /proxies.proxies field")
	}
	g, ok := proxies[group].(map[string]any)
	if !ok {
		// 组名对不上（常见原因：传了去掉 emoji 的显示名）会走到这里
		return nil, fmt.Errorf("未找到代理组 %s", group)
	}
	// all 可能不存在（组里没节点），用 _ 忽略断言结果，nil 时循环自然不执行
	arr, _ := g["all"].([]any)
	// 预分配容量：节点通常几十到几百个，避免 append 反复扩容
	nodes := make([]string, 0, len(arr))
	for _, v := range arr {
		// 元素理论上都是 string，但防御性地判一下：非字符串就跳过而不是塞个 "<nil>"
		if name, ok := v.(string); ok {
			nodes = append(nodes, name)
		}
	}
	return nodes, nil
}

// ---------------- startXxx：UI 侧调用的入口 ----------------
//
// 这一组函数是「按钮 → 后台任务」的桥，模式完全一样：
//
//	① 参数校验（比如设备列表为空就提示先扫描，直接返回）；
//	② begin(op) 抢任务槽，抢不到就返回（begin 里已经写了日志）；
//	③ 写一行「开始…」日志（界面立刻有反馈，不用等网络往返）；
//	④ go workXxx(...) 起 goroutine，函数本身立刻返回，UI 线程不被阻塞。
//
// 第 ③ 步和第 ④ 步的顺序很重要：先写日志再起 goroutine，
// 保证界面上「开始」永远排在「完成」前面（同一个 channel 里顺序是稳定的）。
//
// 这些函数全部只能在 UI 线程调用（它们会写 s.logs / s.busy，
// 而那两个字段只有 UI 线程可以改）。

// startScan 开始扫描设备列表。不需要参数（网段由本机 IP 推断）。
func (s *guiState) startScan() {
	if !s.begin(opScan) {
		return
	}
	go s.workScan()
}

// startInfo 查询一批设备的版本/模式。
//
// 参数：ips —— 目标设备；空列表说明还没扫描，直接提示而不发请求。
func (s *guiState) startInfo(ips []string) {
	if len(ips) == 0 {
		s.log("设备列表为空，先点「扫描设备」")
		return
	}
	if !s.begin(opInfo) {
		return
	}
	s.log("开始查询 %d 台设备的版本/模式…", len(ips))
	go s.workInfo(ips)
}

// startTraffic 刷新一批设备的流量。
//
// 参数：ips —— 目标设备。值得注意的是：这一步不会自动发生，
// 扫描完成后只自动补「版本/模式」（见 apply 里 opScan 的处理），
// 流量要用户点「刷新流量」才拉 —— 因为它是 SSE 流，比普通 GET 贵。
func (s *guiState) startTraffic(ips []string) {
	if len(ips) == 0 {
		s.log("设备列表为空，先点「扫描设备」")
		return
	}
	if !s.begin(opTraffic) {
		return
	}
	s.log("开始刷新 %d 台设备的流量…", len(ips))
	go s.workTraffic(ips)
}

// startLogs 拉取一批设备的日志，每台最多 logLimit 条。
func (s *guiState) startLogs(ips []string) {
	if len(ips) == 0 {
		s.log("设备列表为空，先点「扫描设备」")
		return
	}
	if !s.begin(opLogs) {
		return
	}
	// 条数写进日志，用户就知道「为什么只有 30 条」而不是以为日志被截断了
	s.log("开始拉取 %d 台设备的日志（最多每台 %d 条）…", len(ips), logLimit)
	go s.workLogs(ips, logLimit)
}

// startPushAll 把订阅推送到一批设备。
//
// 参数：ips —— 目标设备；subURL —— 输入框里的订阅地址。
//
// 两个前置校验：设备列表不能空、订阅地址不能空。
// 都通过才开始下载 + 下发（下载是唯一一次外网请求，尽量不做无用功）。
func (s *guiState) startPushAll(ips []string, subURL string) {
	if len(ips) == 0 {
		s.log("设备列表为空，先点「扫描设备」")
		return
	}
	if subURL == "" {
		s.log("请先在输入框填订阅地址")
		return
	}
	if !s.begin(opPushAll) {
		return
	}
	go s.workPushAll(ips, subURL)
}

// startPushOne 只把订阅推送到选中的那一台设备。
//
// 参数：ip —— 必须是明确选中的设备（没选中就不让点，因为「推给谁」有歧义）；
//
//	subURL —— 订阅地址。
//
// 和 startPushAll 的差别就在第一个校验：这里要求 ip 非空，
// 即必须先在左侧点选一台，否则「全部设备」的语义会变成误操作。
func (s *guiState) startPushOne(ip, subURL string) {
	if ip == "" {
		s.log("先在左侧点选一台设备")
		return
	}
	if subURL == "" {
		s.log("请先在输入框填订阅地址")
		return
	}
	if !s.begin(opPushOne) {
		return
	}
	go s.workPushOne(ip, subURL)
}

// startDelete 删除一批设备的订阅（下发空配置）。
func (s *guiState) startDelete(ips []string) {
	if len(ips) == 0 {
		s.log("设备列表为空，先点「扫描设备」")
		return
	}
	if !s.begin(opDelete) {
		return
	}
	s.log("准备清空 %d 台设备的订阅…", len(ips))
	go s.workDelete(ips)
}

// startDetail 加载选中设备的详情（版本 + 模式 + 流量）。
//
// 参数：ip —— 目标设备，调用方保证非空（handleClicks 里已经判过）。
// 不在这里判空：这是「内部入口」，只在明确选中设备时调用；
// 判空只会掩盖调用方的逻辑错误。
func (s *guiState) startDetail(ip string) {
	if !s.begin(opDetail) {
		return
	}
	go s.workDetail(ip)
}

// startGroups 加载某台设备可切换的代理组名单。
func (s *guiState) startGroups(ip string) {
	if !s.begin(opGroups) {
		return
	}
	go s.workGroups(ip)
}

// startNodes 加载某台设备某个代理组下的节点名单。
//
// 参数：ip / group —— 组名是原名（来自 s.groups，不是显示名）。
func (s *guiState) startNodes(ip, group string) {
	if !s.begin(opNodes) {
		return
	}
	s.log("加载 %s 组「%s」的节点…", ip, group)
	go s.workNodes(ip, group)
}

// startSwitch 把某台设备的某个组切到指定节点。
//
// 参数：ip / group / node —— 全部原名。
func (s *guiState) startSwitch(ip, group, node string) {
	if !s.begin(opSwitch) {
		return
	}
	s.log("%s 切换节点 -> %s", ip, node)
	go s.workSwitch(ip, group, node)
}

// startSetMode 把某台设备切到指定模式（rule / global / direct）。
func (s *guiState) startSetMode(ip, mode string) {
	if !s.begin(opSetMode) {
		return
	}
	s.log("%s 切换模式 -> %s", ip, mode)
	go s.workSetMode(ip, mode)
}
