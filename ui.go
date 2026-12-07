// 本文件是整个 GUI 层：窗口、事件循环、状态机、布局全部在这里。
//
// # 先说清楚 Gio 的「立即模式」是怎么跑的
//
// 和 Qt/WinForms 那种「先创建控件、再改控件属性」的保留模式不同，
// Gio 每一帧都会从零执行一遍布局函数（layout 系列）。所以：
//   - 界面上看到的任何东西，都是「这一帧算出来的」，没有任何隐藏的控件对象树；
//   - 唯一能跨帧存活的东西是 widget 对象（Clickable / List / Editor）和
//     我们自己定义的 guiState —— 它们存着「被点过」「滚到哪了」这类交互状态；
//   - 因此 widget 绝不能写成布局函数里的局部变量（每帧新建 = 状态每帧清零 = 点不动），
//     必须挂在 guiState 上。
//
// # 数据是怎么从后台流到界面上的
//
//	worker goroutine（worker.go）
//	    │  s.send(workerMsg{...})          纯数据，不含 widget
//	    ▼
//	msgCh（带缓冲 512 的 channel）          worker 与 UI 之间唯一的桥
//	    │  每帧开头 s.drain() 非阻塞地收
//	    ▼
//	guiState.apply(m)                     把消息合并进状态（只在 UI 线程做）
//	    │
//	    ▼
//	layout(gtx)                           按最新状态重算这一帧长什么样
//	    │  e.Frame(gtx.Ops) 提交
//	    ▼
//	屏幕
//
// 关键约定：worker 只允许做两件事 —— 往 msgCh 发消息、调用 w.Invalidate() 请求重绘。
// 它绝不允许直接改 guiState 的字段，否则就是典型的数据竞争（race）。
package main

import (
	"fmt"         // 字符串格式化：日志行、表头、按钮文案里的 %d / %s
	"image"       // image.Point / image.Rectangle：Gio 的尺寸、坐标、裁切区域都是它
	"image/color" // color.NRGBA：自定义语义色（卡片底、选中态、成功/失败）用它
	"strings"     // strings.Builder + TrimSpace：displayName 里拼字符、去首尾空格
	"time"        // time.Now().Format：日志行首那个 [15:04:05] 时间戳

	"clashControlApp/config" // 本项目的配置包：控制端口、各种超时都是运行时可配的

	"gioui.org/app"             // 窗口与事件循环：app.Window、app.FrameEvent、app.Main
	"gioui.org/layout"          // 布局原语：Flex、Inset、Spacer、List、Context
	"gioui.org/op"              // 绘制指令录制：op.Ops（一帧的指令集）、op.Record（先录后放）
	"gioui.org/op/clip"         // 裁切形状：clip.Rect（矩形）、clip.RRect（圆角矩形）
	"gioui.org/op/paint"        // 填充颜色：paint.FillShape
	"gioui.org/unit"            // 尺寸单位：unit.Dp（设备无关像素）、unit.Sp（字号）
	"gioui.org/widget"          // 交互控件：Clickable（点击状态）、List（滚动列表）、Editor（输入框）
	"gioui.org/widget/material" // Material 风格控件：Button、Label、Caption、Theme
)

// logLimit 每次从每台设备拉取的最大日志条数。
//
// 为什么必须有上限：/logs 是 SSE 长连接，内核不会告诉你「一共有多少条」，
// 只能读一条算一条。不设上限的话，设备一直在跑、日志永远读不完，
// 这个任务就会一直占着任务槽（busy），界面上其他按钮全部点不动。
// 取 30 是因为它刚好能铺满日志区一屏多，再多也看不过来。
const logLimit = 30

// 统一按钮尺寸（单位 dp，最终会乘 DPI 缩放变成物理像素）。
//
// 为什么要钉死：material.Button 的宽度跟着文字长度走（"扫描设备" 比 "刷新流量" 窄），
// 高度也会因为字体度量略有差异。一行并排五个按钮时，宽窄不一、上下不齐非常明显。
// 用固定约束（layout.Exact）钉死之后，所有按钮一样大。
const (
	btnW  = 120 // 工具栏 / 订阅行按钮宽度：够放 5 个中文字 + 左右内边距
	btnH  = 40  // 标准按钮高度：Material 规范 36~44dp，40 的手感与可点面积比较平衡
	btnWS = 76  // 详情区小按钮宽度：只放 "rule" / "global" / "direct" 这类英文单词
	btnHS = 36  // 小按钮高度：和标准按钮拉开层级，又不至于小到点不中
)

// 设备列表的固定列宽（单位 dp）。
//
// 为什么必须固定：如果按内容自适应，版本号长短不同（"v1.19.33" / "v1.18.0"）、
// 流量有时为空，后面的列就会整体左右跳动。固定列宽 + 缺值补 "-"，
// 每一行的同一个字段才会从同一个 x 坐标开始，竖着扫下来是对齐的。
//
// 列宽是按「15sp 字号下最长的典型内容」估的：
//
//	"● 10.10.60.135"（14 字符）→ 122dp
//	"v1.19.33"（9 字符）       → 84dp
//	"global"（6 字符）         → 56dp
//	"4915.2"（6~7 字符的数值） → 96dp，总列多留一点给五位数 → 104dp
const (
	colIP    = 122 // IP 列（含行首的 ● / ○ 选中标记）
	colVer   = 84  // 版本列（Clash 内核版本号）
	colMode  = 56  // 模式列（rule / global / direct）
	colUp    = 96  // 累计上传（MB，单位写在表头，单元格只放数字）
	colDown  = 96  // 累计下载（MB）
	colTotal = 104 // 累计总量（MB）= 上传 + 下载
)

// hintColor 是提示文字的颜色（琥珀色）。
//
// 为什么单独定义：material 主题的 Palette 只有 Bg / Fg / ContrastBg / ContrastFg
// 四个槽位，没有「警告」「提示」这类语义色。而界面上确实需要区分
// 「普通说明」和「需要注意的说明」（比如推送只对运行态生效那条），
// 只能显式指定颜色。琥珀色比纯红温和，适合「注意」而不是「报错」。
var hintColor = color.NRGBA{R: 0xB4, G: 0x5C, B: 0x00, A: 0xFF}

// 详情区的配色。
//
// 为什么自己定义一套：Gio 的 material.Palette 只有四个槽位（见上），
// 没有「卡片底色」「成功/失败」这类语义色。而详情区要靠色块区分信息层级：
// 卡片底 → 普通文字；选中态 → 蓝底；正常 → 绿；出错 → 红。
// 颜色值集中在这里定义，布局代码里就不出现颜色字面量，改配色只改这一处。
var (
	cardBg     = color.NRGBA{R: 0xF6, G: 0xF7, B: 0xFA, A: 0xFF} // 信息卡片的浅灰底（几乎白，只比背景深一点点）
	cardBorder = color.NRGBA{R: 0xDE, G: 0xE2, B: 0xE8, A: 0xFF} // 分隔线 / 卡片描边（中性灰蓝）
	selBg      = color.NRGBA{R: 0xEE, G: 0xF3, B: 0xFC, A: 0xFF} // 设备列表选中行的浅蓝底
	accentBg   = color.NRGBA{R: 0xE8, G: 0xF0, B: 0xFE, A: 0xFF} // 强调底（当前节点行、当前组下拉项）
	accentFg   = color.NRGBA{R: 0x1A, G: 0x4D, B: 0x8F, A: 0xFF} // 强调字（深蓝，配上面的浅蓝底）

	// 非当前项的「安静」配色：浅灰底 + 深灰字。
	// 为什么不沿用主题的蓝色：蓝底在 Material 里是「可点」的默认样式，一排全是蓝，
	// 「当前生效」的那一项就只能靠淡化来区分，反而看着像被禁用。
	// 反过来做 —— 当前的用蓝底（醒目），其余的退成浅灰（安静），层级才清楚。
	quietBg = color.NRGBA{R: 0xEE, G: 0xF1, B: 0xF6, A: 0xFF}
	quietFg = color.NRGBA{R: 0x3B, G: 0x42, B: 0x56, A: 0xFF}

	okBg  = color.NRGBA{R: 0xE6, G: 0xF4, B: 0xEA, A: 0xFF} // 正常（浅绿底）
	okFg  = color.NRGBA{R: 0x1E, G: 0x7B, B: 0x3E, A: 0xFF} // 正常（深绿字）
	badBg = color.NRGBA{R: 0xFD, G: 0xE7, B: 0xE9, A: 0xFF} // 出错（浅红底）
	badFg = color.NRGBA{R: 0xB3, G: 0x26, B: 0x1E, A: 0xFF} // 出错（深红字）
)

// labelCol 是详情区「标签」列的固定宽度（dp）。
//
// 作用：版本 / 模式、累计流量、实时速率、模式切换、代理组这几行的标签，
// 都占同样宽的一格，值就从同一个 x 坐标开始，竖着扫下来天然对齐。
// 宽度按最长的标签估："模式切换" 四个中文字 ≈ 15sp × 4 = 60dp。
const labelCol = 60

// groupFoldThreshold 是「代理组」横向平铺的上限。
//
// 为什么需要：layout.Flex 横向排列不会自动折行，每个组按钮固定 96dp + 8dp 间距，
// 组一多（实测有台设备 15 个组）总宽就超过右侧面板，组名会跑到面板外面，
// 还会把下面的节点列表挤到只剩 0 高度 —— 这正是「代理组显示异常」那次的原因。
// 所以超过这个数量就折叠成「当前组 ▾ + 下拉列表」。
//
// 阈值怎么来的：右栏最小窗口下约 487dp 宽，60（标签）+ 4×(96+8) = 476dp，
// 刚好放得下 4 个。想改折叠时机（比如 3 或 5）只改这一个数字。
const groupFoldThreshold = 4

// modeList 是 Clash 支持的三种模式，数组顺序就是 s.modeBtns 的下标顺序。
//
// 注意三者是「互斥的单选」关系，点哪个就是把内核切到哪个：
//
//	rule   —— 按规则分流（最常用）
//	global —— 全部流量走代理
//	direct —— 全部直连，不走代理
var modeList = []string{"rule", "global", "direct"}

// deviceRow 是设备列表的一行：数据 + 这一行的点击控件绑在一起。
//
// 原理：Clickable 必须长期存活（挂在 guiState 的切片里），
// 才能在帧与帧之间记住「这一行被点过」；如果每帧新建一个，点击状态立刻丢失，
// 表现出来就是「点不动」。这是 Gio 立即模式最容易踩的坑。
type deviceRow struct {
	ip   string           // 设备 IP，同时作为「按 IP 找行」的唯一键（findDevice 用）
	data deviceUpdate     // 这台设备最近一次刷到的数据（版本/模式/流量/错误）
	sel  widget.Clickable // 这一行的点击状态，必须常驻
}

// guiState 集中保存所有「必须跨帧存活」的状态。
//
// 两类东西放在这里：
//  1. 数据状态 —— 设备列表、选中项、日志、代理组、节点（每帧布局要读）；
//  2. 交互控件 —— Clickable / List / Editor（它们内部记着点击、滚动、光标位置）。
//
// 判断标准很简单：某个东西的值需要在「下一帧」还能读到时，它就必须在这里，
// 不能是布局函数的局部变量。
type guiState struct {
	w  *app.Window     // 窗口句柄：worker 靠它调 Invalidate() 请求重绘
	th *material.Theme // Material 主题：字号、配色、控件默认样式都从它来

	devices  []deviceRow // 扫到的设备列表（每行自带 Clickable）
	selected int         // 当前选中的行下标；-1 表示没选中（操作作用于全部设备）
	devList  widget.List // 设备列表的滚动状态（滚到哪、总高多少）

	logs    []string    // 运行日志（已格式化好的整行文本，含时间戳）
	logList widget.List // 日志区的滚动状态

	subEditor widget.Editor // 订阅地址输入框（Editor 内部存文本和光标位置）

	// 工具栏 + 订阅行 + 日志区的按钮。
	// 每个按钮一个独立 Clickable：状态必须分开存，共用一个会互相干扰。
	scanBtn    widget.Clickable    // 扫描设备
	infoBtn    widget.Clickable    // 查版本/模式（批量或单台）
	trafficBtn widget.Clickable    // 刷新流量
	logsBtn    widget.Clickable    // 取日志
	pushAllBtn widget.Clickable    // 批量推送订阅
	pushOneBtn widget.Clickable    // 推送选中设备
	deleteBtn  widget.Clickable    // 删除订阅
	clearBtn   widget.Clickable    // 清空日志
	modeBtns   [3]widget.Clickable // rule / global / direct，下标与 modeList 一一对应
	groupsBtn  widget.Clickable    // 详情区「加载代理组」
	infoBtn2   widget.Clickable    // 详情区「刷新」（重新读版本/模式/流量）

	groups    []string           // 当前设备的可选择代理组名单（只含 type=Selector 的组）
	groupBtns []widget.Clickable // 平铺形态下每个组按钮的点击状态（长度随 groups 同步）
	curGroup  string             // 当前点开看节点的组名

	// 组数超过 groupFoldThreshold 时改走「折叠 + 下拉」：
	// groupToggle 是显示当前组的那一个按钮，groupItems 是下拉列表里的条目，
	// groupMenu 负责下拉列表的滚动状态（组多时靠它内部滚动，不撑高界面）。
	groupToggle widget.Clickable   // 「当前组 ▾」按钮
	groupItems  []widget.Clickable // 下拉列表里每一行的点击状态
	groupMenu   widget.List        // 下拉列表的滚动状态
	groupOpen   bool               // 下拉是否展开

	nodes    []string           // 当前组下的节点名列表（可能是英文原名，带 emoji）
	nodeBtns []widget.Clickable // 每个节点行的点击状态
	nodeList widget.List        // 节点列表的滚动状态
	curNode  int                // 当前选中（正在使用）的节点下标；-1 表示未加载

	busy          taskOp         // 当前正在跑的后台任务类型；opNone 表示空闲（全局只允许一个任务）
	pendingDetail string         // 忙于其他任务时，用户点选设备的详情请求先记在这里，任务结束后补
	msgCh         chan workerMsg // worker → UI 的消息通道（缓冲 512，见 newGUIState）
	booted        bool           // 首帧是否已经自动扫过一轮（避免每帧重复触发扫描）
}

// newGUIState 创建并初始化界面状态。
//
// 参数：w —— 已经配置好标题/尺寸的窗口。
// 返回值：可以直接交给事件循环使用的 *guiState。
//
// 这里的每一项赋值都有原因，不是随便写的：
//   - selected = -1：初始「没有选中设备」，此时所有按钮作用于全部设备；
//   - curNode = -1：节点列表还没加载，用 -1 表示「没有当前节点」；
//   - msgCh 缓冲 512：一次批量刷新 26 台设备，每台最多发 1 条数据 + 若干日志，
//     512 足够吃下一整轮而不让 worker 阻塞（阻塞的 worker 会卡住后面的任务）；
//   - List.Axis = Vertical：material.List 默认是横向的，不设就变成横着滚。
func newGUIState(w *app.Window) *guiState {
	s := &guiState{
		w:        w,
		th:       material.NewTheme(),
		selected: -1,
		curNode:  -1,
		msgCh:    make(chan workerMsg, 512),
	}
	s.th.TextSize = 15 // 全局字号：默认 14 偏小，中文在 15 时最舒服

	// 四个列表都必须是竖向滚动。material.List 的零值是横向，不显式设置会横着排。
	s.devList.Axis = layout.Vertical
	s.logList.Axis = layout.Vertical
	s.groupMenu.Axis = layout.Vertical
	s.nodeListAxis()

	// 订阅地址是单行输入框；Submit 让回车也能提交（配合 Editor 的默认行为）。
	s.subEditor.SingleLine = true
	s.subEditor.Submit = true

	// 第一行日志就把当前配置摊开：排查问题时先看端口和超时对不对。
	s.log("就绪：控制端口 %d，请求超时 %dms，扫描连接超时 %dms",
		config.LocalConfig.ClashPort, config.LocalConfig.Timeout, config.LocalConfig.NetTimeout)
	return s
}

// log 追加一行操作日志。
//
// 参数：format/args —— 就是 fmt.Sprintf 的参数，方便直接写 "选中 %s"。
//
// 注意事项：
//   - 只允许 UI 线程（布局/事件循环那个 goroutine）调用。worker 想写日志，
//     必须通过 s.send(workerMsg{text: ...}) 发回来，由 apply 统一写；
//   - 日志不设上限：单次操作最多几十行，一天下来也到不了几万行，
//     而清空按钮是现成的，没必要再做环形缓冲。
func (s *guiState) log(format string, args ...any) {
	// 格式：[15:04:05] 内容
	// 时间戳放在行首，是为了「按时间顺序扫一眼」时不用在长文本里找时间。
	s.logs = append(s.logs, fmt.Sprintf("[%s] %s",
		time.Now().Format("15:04:05"), fmt.Sprintf(format, args...)))
}

// runGUI 是界面 goroutine 的入口，由 main 里的 go runGUI() 启动。
//
// 返回值：窗口销毁时返回错误（正常关窗返回 nil）。
//
// 为什么要单独一个 goroutine（这是 Gio 的硬性要求，不是风格问题）：
//   - app.Main() 必须占住 main goroutine，它内部要接管系统消息循环
//     （Windows 上是 GetMessage/DispatchMessage），这个循环跟 goroutine 调度器
//     有绑定关系，不能随便挪到别的 goroutine；
//   - 所以真正的窗口逻辑（拿事件、布局、提交帧）只能跑在这个子 goroutine 里。
func runGUI() error {
	w := new(app.Window)
	w.Option(
		// 标题同时被外部工具用来定位窗口（比如自动化截图），别随便改。
		app.Title("ClashControl - 局域网 Clash 设备管理"),
		// 初始窗口尺寸：左栏要放 6 列共 558dp，右栏要放详情卡片，1320 是舒服的起点。
		app.Size(unit.Dp(1320), unit.Dp(810)),
		// 最小尺寸：再小的话右栏的代理组行会挤掉节点列表，所以卡在 1120×700。
		app.MinSize(unit.Dp(1120), unit.Dp(700)),
	)
	s := newGUIState(w)

	// ops 是「这一帧的绘制指令集」。
	// 复用同一个 op.Ops（而不是每帧 new 一个）能避免每帧的内存分配；
	// 每帧开头 NewContext 会把它重置，所以不会越积越多。
	var ops op.Ops

	for {
		// 事件循环：阻塞等一个事件，按类型处理。
		// 事件类型常见三种：FrameEvent（该画一帧了）、DestroyEvent（窗口关了）、
		// 以及各种输入事件（Gio 会把输入事件转换后合并进 FrameEvent 的队列里）。
		switch e := w.Event().(type) {
		case app.DestroyEvent:
			// 用户关窗：返回错误（正常关窗是 nil），交给 main 决定退出码。
			return e.Err

		case app.FrameEvent:
			// ① 先把 worker 攒下的结果并进状态，再布局 —— 顺序不能反，
			//    否则这一帧画出来的还是上一帧的数据，看起来总是慢一拍。
			s.drain()

			// ② 首帧自动扫一次：窗口一打开就有设备列表，不用先手动点按钮。
			//    原理：等到 FrameEvent 才做，是因为此时窗口和事件循环都已就绪，
			//    后台任务里的 Invalidate() 才能正常触发下一次重绘。
			if !s.booted {
				s.booted = true
				s.startScan()
			}

			// ③ 建立本帧的布局上下文（包含尺寸约束、DPI、输入事件队列）。
			gtx := app.NewContext(&ops, e)

			// ④ 先处理点击，再布局。
			//    顺序很关键：Clicked() 会消费掉这一帧的点击事件，
			//    如果放在 layout 之后调用，控件已经画完了，点击就丢了。
			s.handleClicks(gtx)

			// ⑤ 重新算一遍整棵界面（立即模式：每帧都从头算）。
			s.layout(gtx)

			// ⑥ 提交这一帧，把指令集交给 GPU 画到屏幕上。
			e.Frame(gtx.Ops)
		}
	}
}

// drain 每帧开头非阻塞地消费所有待处理消息。
//
// 原理：这里绝不能阻塞 —— 一旦卡在 channel 上，事件循环就不转了，
// 窗口立刻变「未响应」（Windows 会给标题栏加白雾、点击无反应）。
// 所以用 select + default：有多少收多少，收完就走。
//
// 用 for 套 select 而不是 select 里写一个 case：
// 一次可能攒了十几条消息（26 台设备一轮刷新），要全部消费掉再布局，
// 只收一条的话得等十几帧才能显示完整数据。
func (s *guiState) drain() {
	for {
		select {
		case m := <-s.msgCh:
			s.apply(m)
		default:
			// 通道空了，立刻返回，绝不在这里等待
			return
		}
	}
}

// apply 把一条 worker 消息合并进 UI 状态。只在 UI 线程执行（由 drain 调用）。
//
// 参数：m —— worker 发来的一条消息（纯数据，不含任何 widget）。
//
// 消息是「增量」的，一条消息只带它自己那部分字段，所以这里按字段分别处理：
//
//	text/err  → 写日志
//	ips       → 整份替换设备列表
//	groups    → 整份替换代理组列表（并同步控件数量）
//	nodes     → 整份替换节点列表（并同步控件数量）
//	upd       → 按 ip 合并到对应设备行
//	done      → 清 busy，并处理排队中的下一件事
func (s *guiState) apply(m workerMsg) {
	// 文本和错误都只是「加一行日志」，不涉及状态机。
	if m.text != "" {
		s.log("%s", m.text)
	}
	if m.err != nil {
		s.log("失败: %v", m.err)
	}

	// 按任务类型处理「整份替换」类的数据。
	switch m.op {
	case opScan:
		// 注意判 nil 而不是判长度：m.ips == nil 表示「这条消息没带列表」
		// （比如其他任务的消息也走 opScan 分支时），
		// 而空切片 []string{} 表示「扫描完了，一台都没有」—— 后者要把旧列表清掉。
		if m.ips != nil {
			s.devices = make([]deviceRow, 0, len(m.ips))
			for _, ip := range m.ips {
				// 每行一个新的 deviceRow：data 是零值，等后续 info/traffic 消息来填。
				s.devices = append(s.devices, deviceRow{ip: ip})
			}
			// 设备列表整个换掉了，选中项必须清空：
			// 否则 selected 可能指向一个已经不存在（或指向别的设备）的下标。
			s.selected = -1
			s.resetProxyView()
		}

	case opGroups:
		if m.groups != nil {
			s.groups = m.groups
			// 两套点击控件都要跟着组数同步：平铺按钮 + 下拉条目。
			// 不同步会在 handleClicks 里按下标访问时越界 panic。
			s.groupBtns = syncBtns(s.groupBtns, len(s.groups))
			s.groupItems = syncBtns(s.groupItems, len(s.groups))
			// 换设备后默认收起下拉，同时清掉旧的节点列表（那是上一台设备的组）。
			s.groupOpen = false
			s.nodes = nil
			s.nodeBtns = s.nodeBtns[:0]
			s.curNode = -1
		}

	case opNodes:
		if m.nodes != nil {
			s.nodes = m.nodes
			s.nodeBtns = syncBtns(s.nodeBtns, len(s.nodes))
			// 节点列表换了，当前节点标记没有意义了（还没读 /proxies 的 now 字段），先清空。
			s.curNode = -1
		}
	}

	// 按 ip 把数据合并进对应设备行。
	// 放在 switch 之后，是为了让它对任何任务类型都生效（info / traffic / detail / setMode 都会带 upd）。
	if m.ip != "" && m.upd != nil {
		if row := s.findDevice(m.ip); row != nil {
			// merge 只覆盖「有值」的字段：刷新流量时不带上版本，不能把版本清空。
			row.data.merge(m.upd)
		}
	}

	// 任务结束：清掉 busy，并接着处理排队的活。
	if m.done {
		s.busy = opNone
		//  - 扫描结束 → 自动补一轮版本/模式，列表立刻有内容（不用再点一次按钮）；
		//  - 否则如果有用户点选过设备，把他的详情补上（点选时正在忙，只能排队）。
		// 原理：这里 busy 已经清空，startXxx 能正常抢到任务槽，
		// 所以可以在这里直接发起下一个任务，形成「自动接力」。
		if m.op == opScan && len(s.devices) > 0 {
			s.startInfo(s.targets())
		} else if s.pendingDetail != "" {
			ip := s.pendingDetail
			s.pendingDetail = ""
			s.startDetail(ip)
		}
	}
}

// findDevice 按 IP 找到设备行，返回指针以便原地修改数据。
//
// 参数：ip —— 设备 IP。
// 返回值：找到返回 *deviceRow；找不到返回 nil（调用方必须判空）。
//
// 为什么返回指针而不是下标：调用方要直接改 row.data，
// 返回指针省掉一次「下标 → 再取一次」的往返，也避免下标失效时改错行。
// 用线性查找而不是 map：设备数量最多 254 台、每帧最多几十次调用，
// 线性查找的开销可以忽略，而多维护一个 map 反而容易和切片不同步。
func (s *guiState) findDevice(ip string) *deviceRow {
	for i := range s.devices {
		if s.devices[i].ip == ip {
			return &s.devices[i]
		}
	}
	return nil
}

// syncBtns 保证 Clickable 切片的长度恰好等于数据条数 n。
//
// 参数：clicks —— 现有的 Clickable 切片；n —— 需要的新长度。
// 返回值：长度为 n 的切片（不够就补新的，多了就截断）。
//
// 原理：每一行必须有一个「长期存在」的 Clickable 来记住点击状态。
// 所以不能 make([]widget.Clickable, n) 重建 —— 那会把所有行的状态清零；
// 正确做法是「不够就 append 几个新的，多了就截断」，已有的那些原封不动。
//
// len(clicks) > n 时直接 clicks[:n]：多余的 Clickable 丢弃，
// 反正它们对应的数据行已经不存在了，状态留着也没用。
func syncBtns(clicks []widget.Clickable, n int) []widget.Clickable {
	if len(clicks) < n {
		clicks = append(clicks, make([]widget.Clickable, n-len(clicks))...)
	}
	return clicks[:n]
}

// selectedIP 返回当前选中设备的 IP；没有选中时返回空字符串。
//
// 返回值用「空字符串」表示未选中，而不是 (string, bool)：
// 因为后面所有的调用点都是「有值就单台、没值就全部」这一种判断，
// 空串在这里语义上是清楚的，也省掉每个调用点解包两个返回值。
// 同时做了越界保护：selected 可能是 -1，也可能是重扫后失效的旧下标。
func (s *guiState) selectedIP() string {
	if s.selected >= 0 && s.selected < len(s.devices) {
		return s.devices[s.selected].ip
	}
	return ""
}

// targets 返回本次操作要作用在哪些设备上。
//
// 返回值：一个 IP 切片 —— 有选中设备时只有一个元素，否则是全部设备。
//
// 规则（一套按钮同时满足「批量」和「单台」两种用法）：
//   - 选中了某台 → 只操作这一台（避免误伤其他设备）；
//   - 没选中 → 操作列表里的全部设备（批量）。
//
// 容量预分配 len(s.devices)：批量时正好够，避免 append 过程中多次扩容。
func (s *guiState) targets() []string {
	if ip := s.selectedIP(); ip != "" {
		return []string{ip}
	}
	ips := make([]string, 0, len(s.devices))
	for _, d := range s.devices {
		ips = append(ips, d.ip)
	}
	return ips
}

// handleClicks 统一处理这一帧的所有点击。
//
// 参数：gtx —— 本帧的布局上下文（Clicked 需要它来判断「这一帧有没有点在我身上」）。
//
// 原理：Clicked(gtx) 必须在对应控件的 Layout 之前调用 ——
// Layout 会把这一帧的输入事件消费掉，之后再看就已经是「没被点」了。
// 这也是为什么本函数在 runGUI 里先于 s.layout(gtx) 执行。
//
// 结构上刻意分成两段：
//
//	上半段 —— 全局按钮（不依赖选中状态），任何时候都可点；
//	下半段 —— 详情区按钮，只有选中了设备才有意义，所以先判 ip == "" 就 return。
func (s *guiState) handleClicks(gtx layout.Context) {
	// ---------- 全局按钮 ----------
	if s.scanBtn.Clicked(gtx) {
		s.startScan()
	}
	if s.infoBtn.Clicked(gtx) {
		s.startInfo(s.targets())
	}
	if s.trafficBtn.Clicked(gtx) {
		s.startTraffic(s.targets())
	}
	if s.logsBtn.Clicked(gtx) {
		s.startLogs(s.targets())
	}
	if s.clearBtn.Clicked(gtx) {
		// 只清空，不再补一行「已清空」—— 否则点完还剩一条，看着像没清干净。
		s.logs = s.logs[:0]
	}

	// ---------- 订阅相关 ----------
	if s.pushAllBtn.Clicked(gtx) {
		s.startPushAll(s.targets(), s.subEditor.Text())
	}
	if s.pushOneBtn.Clicked(gtx) {
		// 单台推送必须明确指定设备，所以传 selectedIP() 而不是 targets()
		s.startPushOne(s.selectedIP(), s.subEditor.Text())
	}
	if s.deleteBtn.Clicked(gtx) {
		s.startDelete(s.targets())
	}

	// ---------- 设备行点击：选中 / 取消选中 ----------
	// 点设备行：选中并加载详情；再点同一行则取消选中。
	// 原理：selected 为 -1 时，上面所有按钮的 targets() 会回到「作用于全部设备」，
	// 所以必须有办法回到未选中状态，否则会一直被限制在单台设备上。
	for i := range s.devices {
		if s.devices[i].sel.Clicked(gtx) {
			// 再点一次同一行 = 取消选中，回到「作用于全部设备」。
			if s.selected == i {
				s.selected = -1
				s.resetProxyView()
				s.log("取消选中 %s，操作将作用于全部设备", s.devices[i].ip)
				continue // 注意是 continue，不是 break：其他行也要处理（虽然本帧只可能点一行）
			}
			// 选中新的一行：先清掉上一台设备留下的代理组/节点，再加载新详情。
			s.selected = i
			s.resetProxyView()
			s.log("选中 %s，操作只作用于这一台（再点一次可取消）", s.devices[i].ip)
			if s.busy != opNone {
				// 正在跑别的任务（比如批量刷新流量）：
				// 不能直接启动详情任务（任务槽已占），先记下来，任务结束后自动加载。
				s.pendingDetail = s.devices[i].ip
				s.log("当前任务结束后自动加载 %s 的详情", s.devices[i].ip)
			} else {
				s.startDetail(s.devices[i].ip)
			}
		}
	}

	// ---------- 下面全是详情区按钮：没选中设备就没必要处理 ----------
	ip := s.selectedIP()
	if ip == "" {
		return
	}

	// 详情区的「刷新」（重新读版本/模式/流量）和「加载代理组」
	if s.infoBtn2.Clicked(gtx) {
		s.startDetail(ip)
	}
	if s.groupsBtn.Clicked(gtx) {
		s.startGroups(ip)
	}

	// 模式切换：下标 i 直接对应 modeList[i]，所以传给后台的是模式名字符串。
	for i := range s.modeBtns {
		if s.modeBtns[i].Clicked(gtx) {
			s.startSetMode(ip, modeList[i])
		}
	}

	// 折叠形态：点「当前组 ▾」展开 / 收起下拉。
	// 这里只切开关，不请求数据 —— 组名单在选中设备时就已经拿到了。
	if s.groupToggle.Clicked(gtx) {
		s.groupOpen = !s.groupOpen
	}

	// 代理组按钮：平铺按钮和下拉条目都要判，因为两种形态共用同一份 groups 数据。
	// s.groupBtns / s.groupItems 的长度由 syncBtns 保证，与 groups 等长，不会越界。
	for i := range s.groups {
		if s.groupBtns[i].Clicked(gtx) {
			s.curGroup = s.groups[i]
			s.startNodes(ip, s.curGroup)
		}
		if s.groupItems[i].Clicked(gtx) {
			s.curGroup = s.groups[i]
			s.groupOpen = false // 选完自动收起，回到干净的界面
			s.startNodes(ip, s.curGroup)
		}
	}

	// 节点按钮：点了就把内核切到这个节点。
	// 先本地置 curNode（界面立刻高亮），后台请求成功后数据回填，失败只写日志。
	for i := range s.nodes {
		if s.nodeBtns[i].Clicked(gtx) {
			s.curNode = i
			s.startSwitch(ip, s.curGroup, s.nodes[i])
		}
	}
}

// resetProxyView 清空代理组 / 节点的展示状态。
//
// 什么时候调用：换设备、取消选中、重扫设备列表。
// 为什么必须清：这些数据都是「上一台设备」的，留着会让人以为新设备也有这些组；
// 尤其是 curGroup，留着旧组名会让后台拿一个本机不存在的组去查，白跑一次请求。
//
// 注意这里用的是 xxx[:0] 而不是 xxx = nil：
// 切片的底层数组留着，下次 syncBtns 补元素时可以复用，少一次内存分配；
// 而 groups / nodes 这种字符串切片没有控件状态，直接置 nil 更干脆。
func (s *guiState) resetProxyView() {
	s.groups = nil
	s.groupBtns = s.groupBtns[:0]
	s.groupItems = s.groupItems[:0]
	s.groupOpen = false
	s.curGroup = ""
	s.nodes = nil
	s.nodeBtns = s.nodeBtns[:0]
	s.curNode = -1
}

// nodeListAxis 把节点列表设成竖向滚动。
//
// 抽成独立函数只是为了让 newGUIState 短一点 —— 四个列表的设置方式一样，
// 单独写一行比塞进初始化里更好读。
func (s *guiState) nodeListAxis() { s.nodeList.Axis = layout.Vertical }

// ---------------- 布局 ----------------

// layout 是整窗的顶层布局：标题 → 工具栏 → 订阅行 → 提示 → 主体（左右分栏）→ 日志 → 状态栏。
//
// 参数：gtx —— 本帧上下文（含窗口尺寸约束）。
// 返回值：整窗占用的尺寸（正常就是窗口大小）。
//
// 核心原理（Gio 的 Flex 只有两种子项）：
//
//	layout.Rigid(w)     —— 按内容自身高度分配，不可压缩。用于标题、工具栏这类固定高度；
//	layout.Flexed(k, w) —— 按权重 k 瓜分「剩余」空间，会被压缩/拉伸。用于主体和日志区。
//
// 所以整窗高度不够时，被压缩的永远是 Flexed 的那两块（主体、日志），
// 而标题、工具栏、状态栏的高度保持不变 —— 这正是我们想要的优先级。
//
// 主体 : 日志 = 1.6 : 0.9 ≈ 64% : 36%。
// 为什么日志给这么多：拉日志是这个工具的主功能之一，只有三四行高的话根本没法读。
func (s *guiState) layout(gtx layout.Context) layout.Dimensions {
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(s.layoutHeader),
		layout.Rigid(s.layoutToolbar),
		layout.Rigid(s.layoutSubRow),
		layout.Rigid(s.layoutNotice),
		layout.Flexed(1.6, s.layoutMain),
		layout.Flexed(0.9, s.layoutLogs),
		layout.Rigid(s.layoutStatus),
	)
}

// layoutHeader 是顶部标题行：「ClashControl」大标题 + 当前配置摘要。
//
// 把端口/超时放在标题旁边，是因为这三个值决定了「为什么连不上设备」：
// 端口不对 → 全都失败；超时太短 → 部分设备超时。排查时第一眼就要能看到。
func (s *guiState) layoutHeader(gtx layout.Context) layout.Dimensions {
	th := s.th
	return layout.Inset{Top: unit.Dp(12), Bottom: unit.Dp(2), Left: unit.Dp(16), Right: unit.Dp(16)}.
		Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(material.H6(th, "ClashControl").Layout),
				// 标题和说明之间留 12dp，避免两段文字黏在一起。
				layout.Rigid(layout.Spacer{Width: unit.Dp(12)}.Layout),
				// Caption 是小号灰字：作为大标题的补充信息，不能抢视觉重心。
				layout.Rigid(material.Caption(th, fmt.Sprintf(
					"端口 %d · 请求超时 %dms · 扫描超时 %dms",
					config.LocalConfig.ClashPort, config.LocalConfig.Timeout, config.LocalConfig.NetTimeout,
				)).Layout),
			)
		})
}

// layoutToolbar 是工具栏：扫描 / 查版本模式 / 刷新流量 / 取日志 + 右侧用法提示。
//
// 四个按钮用 btn() 统一成 120×40，间距用 gap() 统一 8dp —— 挨个手写 Spacer
// 容易出现有的地方 6dp 有的 10dp，看起来就不齐。
func (s *guiState) layoutToolbar(gtx layout.Context) layout.Dimensions {
	th := s.th
	return layout.Inset{Left: unit.Dp(16), Right: unit.Dp(16), Bottom: unit.Dp(6)}.
		Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(btn(th, &s.scanBtn, "扫描设备")),
				gap(),
				layout.Rigid(btn(th, &s.infoBtn, "查版本/模式")),
				gap(),
				layout.Rigid(btn(th, &s.trafficBtn, "刷新流量")),
				gap(),
				// 按钮文案里带上条数，省得用户还要去回想「最多取多少条」。
				layout.Rigid(btn(th, &s.logsBtn, fmt.Sprintf("取日志(%d)", logLimit))),
				gap(),
				// 弹性占位把后面的提示推到行尾。
				// 必须用 fill（返回 Constraints.Min），不能返回空的 Dimensions，原理见 fill 的注释。
				layout.Flexed(1, fill),
				layout.Rigid(material.Caption(th, "未选中设备时，操作作用于全部设备").Layout),
			)
		})
}

// layoutSubRow 是订阅行：一个占满剩余宽度的输入框 + 三个操作按钮。
//
// 输入框用 Flexed(1) 吃掉剩余宽度：订阅 URL 很长，给固定宽度会看不全，
// 而按钮宽度是固定的（button 内容长度已知），所以让输入框去适应窗口。
func (s *guiState) layoutSubRow(gtx layout.Context) layout.Dimensions {
	th := s.th
	return layout.Inset{Left: unit.Dp(16), Right: unit.Dp(16), Bottom: unit.Dp(10)}.
		Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					// hint 文案用真实 URL 的形状，比「请输入地址」更有指导性
					return material.Editor(th, &s.subEditor, "订阅地址，如 https://example.com/api/v1/client/subscribe?token=...").Layout(gtx)
				}),
				gap(),
				layout.Rigid(btn(th, &s.pushAllBtn, "批量推送")),
				gap(),
				layout.Rigid(btn(th, &s.pushOneBtn, "推送选中")),
				gap(),
				layout.Rigid(btn(th, &s.deleteBtn, "删除订阅")),
			)
		})
}

// layoutNotice 是订阅行下方的常驻说明，声明「推送 / 删除」的作用边界。
//
// 为什么要专门占两行界面写这个：这两个按钮看起来像「改配置」，
// 实际只是改内核内存。不说明的话，用户会以为推上去就永久生效，
// 重启或客户端切换配置后发现全丢了，还以为是工具坏了。
//
// 依据（mihomo 源码 hub/route/configs.go 的 updateConfigs）：
//
//	payload 走 executor.ParseWithBytes，再交给 executor.ApplyConfig，
//	整个过程没有任何写文件动作 —— 改的只是「运行中的内核内存」。
//
// 所以推上去的配置不会落盘，两种情况下必然失效：
//  1. 内核重启：按启动参数 -f 指定的配置文件重新加载，内存改动全部丢弃；
//  2. 客户端重新加载配置：Clash Verge / FlClash / ClashN 这类带界面的客户端
//     自己维护 profile 文件，在启动、切换配置、更新订阅、点「重载」时都会用
//     它自己的 profile 调 PUT /configs，把这里推的内容整份替换掉。
//
// 反过来，如果设备上只有裸内核（没有托管客户端），推送不会被客户端覆盖，
// 但内核一重启照样丢失。结论对两种部署都成立：这只是临时生效。
func (s *guiState) layoutNotice(gtx layout.Context) layout.Dimensions {
	th := s.th
	// 第二行用全角空格缩进对齐第一行的正文（避开「注意：」三个字），
	// 这样两行看起来是一个段落的两个自然行，而不是两条独立说明。
	lines := []string{
		"注意：推送 / 删除只对内核「当前运行」生效，不会写进设备的配置文件。",
		"　　　内核重启，或 Clash 客户端切换配置 / 更新订阅 / 重开应用后，会被它自己的配置覆盖回来；「删除订阅」同样是临时的。",
	}
	return layout.Inset{Left: unit.Dp(16), Right: unit.Dp(16), Bottom: unit.Dp(8)}.
		Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			// 两行都用琥珀色（hintColor）：说明性文字要和普通正文区分开，
			// 但又不该用报错的红色 —— 这是「注意」不是「出错」。
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(th, lines[0])
					lbl.Color = hintColor
					return lbl.Layout(gtx)
				}),
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					lbl := material.Caption(th, lines[1])
					lbl.Color = hintColor
					return lbl.Layout(gtx)
				}),
			)
		})
}

// layoutMain 是左右分栏的主体区：左边设备列表，右边选中设备的详情。
//
// 比例 1.2 : 1（不是 1 : 1）的原因：左侧要放 6 列固定列宽共 558dp，
// 右侧详情卡片最宽的元素只有三四百 dp。给左边多一点，列才不会被挤出去。
// 注意左边用的是 Flexed 而不是 Rigid —— Rigid 会按「内容想要多宽」申请，
// 而表格列的宽度是写死的，Rigid 下反而会跟右侧争抢。
func (s *guiState) layoutMain(gtx layout.Context) layout.Dimensions {
	return layout.Inset{Left: unit.Dp(16), Right: unit.Dp(16), Bottom: unit.Dp(8)}.
		Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal}.Layout(gtx,
				layout.Flexed(1.2, s.layoutDevices),
				// 两栏之间留 16dp 空白当分隔，比画一条竖线更轻。
				layout.Rigid(layout.Spacer{Width: unit.Dp(16)}.Layout),
				layout.Flexed(1, s.layoutDetail),
			)
		})
}

// layoutDevices 是左侧设备列表：标题 + 表头 + 分隔线 + 可滚动的表格。
//
// 结构上分三段（Rigid / Rigid / Flexed）：
//
//	标题「在线设备 (n)」      Rigid  固定高度
//	表头 + 分隔线             Rigid  固定高度
//	表格本体                  Flexed 吃掉剩余高度，内部滚动
//
// 这样窗口变矮时，缩的只有表格本体，表头永远在 —— 列名看不见的表格是没法读的。
func (s *guiState) layoutDevices(gtx layout.Context) layout.Dimensions {
	th := s.th
	count := len(s.devices) // 先取出来：闭包里反复 len() 没必要，也让下面判断更直观
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(material.Body2(th, fmt.Sprintf("在线设备 (%d)", count)).Layout),

		// 表头：和下面每一行使用完全相同的列宽和同样的 fixedCell 包裹，
		// 列名才能和数值严格对齐 —— 这是「固定列宽」方案的另一半，
		// 只固定行不固定表头的话，表头还是会对不上。
		// 单位统一写在列名里（MB），单元格只留数字，读起来是纯数值表格。
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// 左内缩 4dp：表体和表头用同一个起点，列名才对得上数值
			return layout.Inset{Left: unit.Dp(4)}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Rigid(fixedCell(colIP, material.Caption(th, "IP 地址").Layout)),
					layout.Rigid(fixedCell(colVer, material.Caption(th, "版本").Layout)),
					layout.Rigid(fixedCell(colMode, material.Caption(th, "模式").Layout)),
					layout.Rigid(fixedCell(colUp, material.Caption(th, "上传↑ (MB)").Layout)),
					layout.Rigid(fixedCell(colDown, material.Caption(th, "下载↓ (MB)").Layout)),
					layout.Rigid(fixedCell(colTotal, material.Caption(th, "总 (MB)").Layout)),
				)
			})
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
		// 一条 1dp 的浅灰线：表头和表体之间需要边界，光靠间距区分不够明显。
		layout.Rigid(hline),
		layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),

		// 表格本体：Flexed 吃满剩余高度，内部由 material.List 负责滚动。
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			if count == 0 {
				return material.Caption(th, "（点上方「扫描设备」）").Layout(gtx)
			}
			return material.List(th, &s.devList).Layout(gtx, count,
				func(gtx layout.Context, i int) layout.Dimensions {
					row := &s.devices[i]
					sel := i == s.selected

					// body 是「这一行长什么样」，不含点击和底色。
					// 抽成闭包是为了让下面「选中 / 未选中」两条路径复用同一份内容绘制。
					body := func(gtx layout.Context) layout.Dimensions {
						// 行首标记：实心 ● 表示选中，空心 ○ 表示未选中。
						// 用字符而不是画圆，省一次绘制，也不占额外宽度（在 IP 列里）。
						mark := "○"
						if sel {
							mark = "●"
						}
						// 三列流量各自固定宽度，缺值统一 "-"：
						// 这样不管某台设备有没有流量，后面的列都不会左右跳动。
						up, down, tot := trafficCells(row.data)
						return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(4)}.
							Layout(gtx, func(gtx layout.Context) layout.Dimensions {
								return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
									// 六列全部套 fixedCell：宽度写死，内容超长就省略号（cell2 里有 MaxLines=1）
									layout.Rigid(fixedCell(colIP, cell2(th, mark+" "+row.ip))),
									layout.Rigid(fixedCell(colVer, cell2(th, dash(row.data.Version)))),
									layout.Rigid(fixedCell(colMode, cell2(th, dash(row.data.Mode)))),
									layout.Rigid(fixedCell(colUp, cell2(th, up))),
									layout.Rigid(fixedCell(colDown, cell2(th, down))),
									layout.Rigid(fixedCell(colTotal, cell2(th, tot))),
								)
							})
					}

					// row.sel.Layout 把「点击区域」和「视觉内容」分离：
					// Clickable 只负责收集点击，具体画什么由我们决定（这里画的是整行）。
					// 所以整行都能点，而不是只有文字能点。
					return row.sel.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						// 选中行铺一层浅蓝底：六列表格很长，只有「●」一个小符号的话，
						// 滚动时很容易找不到自己刚点的是哪一行。
						if sel {
							return bgFill(gtx, selBg, body)
						}
						return body(gtx)
					})
				})
		}),
	)
}

// layoutDetail 是右侧详情区：选中设备的版本/模式/流量 + 模式切换 + 代理组 + 节点列表。
//
// 没选中设备时只显示一句提示，不做任何请求 —— 详情区的所有内容都依赖「哪一台」，
// 没有明确的对象就没法展示。
func (s *guiState) layoutDetail(gtx layout.Context) layout.Dimensions {
	th := s.th
	ip := s.selectedIP()
	if ip == "" {
		return layout.UniformInset(unit.Dp(10)).Layout(gtx,
			material.Caption(th, "（在左侧选中一台设备，这里显示版本、模式、流量和节点）").Layout)
	}

	// 分区顺序：标题 → 信息卡片（含流量表）→ 模式切换 → 代理组 → 节点/组下拉。
	// 每一块都是 Rigid（按内容给高度），只有最后的节点列表用 Flexed 吃掉剩余空间，
	// 这样窗口拉高拉矮时，压缩的永远是节点列表，不会把上面的信息挤变形。
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		layout.Rigid(s.layoutDetailHead),
		layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
		layout.Rigid(s.layoutDetailCard),
		layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
		layout.Rigid(s.layoutModeBtns),
		layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
		layout.Rigid(s.layoutGroupBtns),
		layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
		// 展开下拉时这块区域暂时让给组列表，收起时回到节点列表；
		// 二选一渲染而不是上下叠，避免组列表再把节点列表压成 0 高。
		layout.Flexed(1, s.layoutPickArea),
	)
}

// layoutDetailHead 是详情区顶部：「设备详情」小字 + IP 大字 + 状态标签。
//
// 把 IP 放大是有意为之 —— 多设备环境下，先确认「现在操作的是哪台」再点按钮，
// 小字标题和 IP 挤在一行会让人误读成同一个层级。
func (s *guiState) layoutDetailHead(gtx layout.Context) layout.Dimensions {
	th := s.th
	// 能走到这里说明 selectedIP() 非空，所以 s.selected 一定合法，可以直接取。
	d := &s.devices[s.selected]

	// 状态标签：有错误显示红底「有错误」，否则绿底「正常」。
	// 不再把错误文本塞进标题行，长错误会撑宽整行、把 IP 挤成省略号。
	// 完整的错误信息放在卡片里单独一行展示（见 layoutDetailCard）。
	bg, fg, txt := okBg, okFg, "正常"
	if d.data.Err != "" {
		bg, fg, txt = badBg, badFg, "有错误"
	}

	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			// 小字标题往下压 2dp：中文字形没有西文那种下伸部，
			// 和后面的 IP 居中对齐时视觉重心偏高，微调一下才看着是同一行。
			return layout.Inset{Bottom: unit.Dp(2)}.Layout(gtx,
				material.Caption(th, "设备详情").Layout)
		}),
		layout.Rigid(layout.Spacer{Width: unit.Dp(10)}.Layout),
		// IP 用 Flexed 吃中间：窗口变窄时压缩的是 IP 的显示宽度（超长就省略号），
		// 而不是把右边的状态标签挤出屏幕。
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			l := material.Subtitle1(th, d.ip)
			l.MaxLines = 1
			l.Truncator = "…"
			return l.Layout(gtx)
		}),
		layout.Rigid(chip(th, txt, bg, fg)),
	)
}

// layoutDetailCard 把「版本 / 模式 / 代理组」和流量表收进同一张浅灰卡片。
//
// 为什么合成一张卡：详情区高度是从整窗按比例分下来的，卡片上下各留一圈内边距
// 才能把信息「归拢」；拆成两张卡就要多付一圈内边距 + 一段间距，
// 在 760dp 高的窗口里这段空间正好是节点列表少一行的量。
func (s *guiState) layoutDetailCard(gtx layout.Context) layout.Dimensions {
	th := s.th
	d := &s.devices[s.selected]

	// 代理组数量：还没加载时显示 "-"，加载后显示 "n 个"。
	// 不显示具体组名 —— 下面代理组那一行已经有组名按钮了，这里只是数量概览。
	groups := "-"
	if len(s.groups) > 0 {
		groups = fmt.Sprintf("%d 个", len(s.groups))
	}

	return card(gtx, func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
			// 三列各占 1/3：填满面板宽度，窗口拉宽时一起变宽，不会留半截空白。
			// 「当前组」不放在这里 —— 下面代理组按钮上已经显示当前组名，重复一遍是噪声。
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
					layout.Flexed(1, field(th, "版本", dash(d.data.Version))),
					layout.Flexed(1, field(th, "模式", dash(d.data.Mode))),
					layout.Flexed(1, field(th, "代理组", groups)),
				)
			}),
			layout.Rigid(layout.Spacer{Height: unit.Dp(8)}.Layout),
			layout.Rigid(s.layoutTrafficTable),

			// 错误信息：只在有错误时占一行，没错误时返回零尺寸（不占高度）。
			// 这里返回 layout.Dimensions{} 是安全的 —— 外层是 Vertical Flex 的 Rigid，
			// 零尺寸就等价于「这块不存在」，不会影响后面的控件（横向 Flex 才有那个坑）。
			layout.Rigid(func(gtx layout.Context) layout.Dimensions {
				if d.data.Err == "" {
					return layout.Dimensions{}
				}
				// 错误单独占一行、红色显示：允许折行（不走 cell1 的单行截断），
				// 排查问题时要能看全整条错误信息。
				return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
					layout.Rigid(layout.Spacer{Height: unit.Dp(6)}.Layout),
					layout.Rigid(func(gtx layout.Context) layout.Dimensions {
						l := material.Caption(th, "最近错误: "+d.data.Err)
						l.Color = badFg
						return l.Layout(gtx)
					}),
				)
			}),
		)
	})
}

// layoutTrafficTable 是详情区的流量表。
//
// 为什么改成表格：原来是一行「累计(MB) ↑692.5 ↓4915.2 总 5607.7」，
// 三个数字位数一变，位置就跟着漂，读起来还得先分辨哪个是上传、哪个是下载。
// 现在和左侧列表同一套规则 —— 列名带单位、单元格只放数字、列宽固定，
// 上传永远在第二列、总永远在第四列，两台设备之间横向可比。
//
// 结构：表头行（标签列 + 三列名）+ 数值行（标签列 + 三个数字）+ 实时速率行。
// 三列用 Flexed(1) 均分：卡片宽度随窗口变化，均分能保证三列永远等宽且填满。
func (s *guiState) layoutTrafficTable(gtx layout.Context) layout.Dimensions {
	th := s.th
	d := &s.devices[s.selected]
	up, down, tot := trafficCells(d.data)

	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		// 表头：首格空出标签列，后三格与数值行用同样的 Flexed 比例
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(fixedCell(labelCol, material.Caption(th, "流量").Layout)),
				layout.Flexed(1, material.Caption(th, "上传↑ (MB)").Layout),
				layout.Flexed(1, material.Caption(th, "下载↓ (MB)").Layout),
				layout.Flexed(1, material.Caption(th, "总 (MB)").Layout),
			)
		}),

		// 数值行：全是累计值，单位在表头，单元格只留一位小数。
		// 用 cell1（Body1）而不是 cell2（Body2）：数值是这一块的主角，字号大一档。
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(fixedCell(labelCol, material.Caption(th, "累计").Layout)),
				layout.Flexed(1, cell1(th, up)),
				layout.Flexed(1, cell1(th, down)),
				layout.Flexed(1, cell1(th, tot)),
			)
		}),

		layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),

		// 实时速率不并入上面三列：量纲是「字节/秒」，换成 MB 会全变成 0.0
		// （26 KB/s ≈ 0.02 MB），三列数字全废。所以单独一行，用自适应单位。
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
				layout.Rigid(fixedCell(labelCol, material.Caption(th, "实时速率").Layout)),
				layout.Flexed(1, cell2(th, trafficRate(d.data))),
			)
		}),
	)
}

// layoutModeBtns 是「模式切换」这一行：标签 + 三个模式按钮 + 刷新按钮。
//
// 选中态的表达方式：当前生效的模式用主题蓝（醒目），其余退成浅灰（安静）。
// 详见 quietBg / quietFg 的注释 —— 这是刻意反过来做的，蓝底表示「正在用」。
//
// 为什么按钮里还要放一个「刷新」：切完模式后内核状态可能和界面不一致（比如别人改的），
// 有个就地刷新的入口，不用去点工具栏那一排。
func (s *guiState) layoutModeBtns(gtx layout.Context) layout.Dimensions {
	th := s.th
	cur := ""
	if s.selected >= 0 && s.selected < len(s.devices) {
		cur = s.devices[s.selected].data.Mode
	}
	// children 先装标签，再循环追加按钮 ——
	// 因为 Flex 的子项数量取决于 modeList 长度，只能动态拼。
	children := []layout.FlexChild{
		layout.Rigid(fixedCell(labelCol, material.Caption(th, "模式切换").Layout)),
	}
	for i, mode := range modeList {
		// 当前生效的模式保持主题蓝（醒目），其余退成浅灰。
		bg, fg := quietBg, quietFg
		if mode == cur {
			// 零值 = 用主题默认配色。btnSizedEx 里判 bg.A != 0，
			// 所以传零值就等于「不覆盖颜色」，走 material.Button 的原生蓝底。
			bg, fg = color.NRGBA{}, color.NRGBA{}
		}
		children = append(children,
			// 下标 i 与 modeList 一一对应，handleClicks 里靠它反查模式名
			layout.Rigid(btnSizedEx(th, &s.modeBtns[i], mode, btnWS, btnHS, bg, fg)),
			gap(),
		)
	}
	children = append(children,
		layout.Rigid(btnSized(th, &s.infoBtn2, "刷新", btnWS, btnHS)),
	)
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, children...)
}

// layoutGroupBtns 是「代理组」这一行，有四种状态：
//
//	① 还没加载过（groups 为空）→ 一个「加载代理组」按钮
//	② 组数 > 阈值            → 折叠成「当前组 ▾」下拉（见 layoutGroupPicker）
//	③ 组数 ≤ 阈值            → 直接平铺全部按钮
//	（④ 展开下拉时，列表本身由 layoutPickArea 负责，不在这里）
//
// 为什么要分状态而不是一律平铺：layout.Flex 横向排列不会自动折行，
// 组一多（实测 15 个）总宽就超出面板，组名跑到面板外面，还会挤掉节点列表。
func (s *guiState) layoutGroupBtns(gtx layout.Context) layout.Dimensions {
	th := s.th
	// ① 没加载过：只给一个入口按钮，不显示空的组行
	if len(s.groups) == 0 {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(fixedCell(labelCol, material.Caption(th, "代理组").Layout)),
			layout.Rigid(btnSized(th, &s.groupsBtn, "加载代理组", 104, btnHS)),
		)
	}
	// ② 组数多：折叠成一个下拉选择器，横向只占一个按钮的宽度。
	if len(s.groups) > groupFoldThreshold {
		return s.layoutGroupPicker(gtx)
	}
	// ③ 组数少：直接平铺，一眼能看到全部，比下拉少一次点击。
	children := []layout.FlexChild{
		layout.Rigid(fixedCell(labelCol, material.Caption(th, "代理组").Layout)),
	}
	for i, name := range s.groups {
		// 组名长短差别很大（"GLOBAL" 和 "Ⓜ️ 微软服务" 并排），
		// 统一宽度 + 超长截断，避免这一行参差不齐、文字压到相邻按钮上；
		// 当前组用蓝底、其余浅灰，和模式按钮同一套「选中」视觉。
		// 注意截断的是 displayName(name) 的结果（去掉 emoji 后的样子），
		// 但 s.groups[i] 里存的仍是原名 —— 切组时要用原名发给内核。
		bg, fg := quietBg, quietFg
		if name == s.curGroup {
			bg, fg = color.NRGBA{}, color.NRGBA{}
		}
		children = append(children, layout.Rigid(
			btnSizedEx(th, &s.groupBtns[i], truncateRunes(displayName(name), 8), 96, btnHS, bg, fg)))
		// 最后一个按钮后面不加间距，否则右边缘会多出 8dp 空气
		if i < len(s.groups)-1 {
			children = append(children, gap())
		}
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx, children...)
}

// layoutGroupPicker 是组数过多时的折叠形态：一行「当前组 ▾」。
//
// 原理：把 N 个按钮压缩成 1 个，横向宽度与组数无关，天然不会溢出。
// 这是解决「Flex 不折行」最省事的办法 —— 不用自己算换行，
// 也不用引入 Flow 式的布局（Gio 0.10.3 里没有 layout.Flow）。
func (s *guiState) layoutGroupPicker(gtx layout.Context) layout.Dimensions {
	th := s.th
	cur := s.curGroup
	if cur == "" {
		// 还没选过任何组：按钮上写「选择代理组」而不是空白，明确告诉用户这里能点
		cur = "选择代理组"
	}
	// 箭头指示展开状态：▾ 收起（点开有东西），▴ 展开（点一下收起）
	arrow := " ▾"
	if s.groupOpen {
		arrow = " ▴"
	}
	return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
		layout.Rigid(fixedCell(labelCol, material.Caption(th, "代理组").Layout)),
		// 宽度固定 180dp：组名长度差别大，按钮跟着文字变长会让整行左右跳
		layout.Rigid(btnSized(th, &s.groupToggle, truncateRunes(displayName(cur), 12)+arrow, 180, btnHS)),
		gap(),
		// 右侧补一句数量提示，避免用户以为「只有一个组」
		layout.Rigid(material.Caption(th, fmt.Sprintf("共 %d 组，点开选择", len(s.groups))).Layout),
	)
}

// layoutPickArea 是详情区底部那块「吃剩余高度」的区域：
// 默认显示节点列表；代理组下拉展开时，临时改显示组列表。
//
// 为什么复用同一块区域而不是在组行下面另开一块：
// 详情区高度是被窗口高度分出来的（Flexed），另开一块 152dp 的下拉会把
// 节点列表压到 0 高度 —— 那正是这次「显示异常」的表现之一。
// 复用同一块区域后，展开下拉不改变任何固定高度，节点列表只是被临时替换。
func (s *guiState) layoutPickArea(gtx layout.Context) layout.Dimensions {
	// 两个条件都要满足：下拉是展开的，且确实是折叠形态（组数超过阈值才可能有下拉）。
	// 组数少的时候没有下拉，groupOpen 即使是 true 也忽略。
	if s.groupOpen && len(s.groups) > groupFoldThreshold {
		return s.layoutGroupMenu(gtx)
	}
	return s.layoutNodes(gtx)
}

// layoutGroupMenu 是展开后的组列表，直接吃满 layoutPickArea 给的高度，
// 再由 material.List 内部滚动 —— 组再多也只是滚动，不会撑破布局。
func (s *guiState) layoutGroupMenu(gtx layout.Context) layout.Dimensions {
	th := s.th
	return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
		// 顶部一行提示：告诉用户「选完会自动收起」，避免他以为要再点一次按钮
		layout.Rigid(func(gtx layout.Context) layout.Dimensions {
			lbl := material.Caption(th, fmt.Sprintf("选择代理组（共 %d 组，选完自动收起）", len(s.groups)))
			lbl.Color = hintColor
			return lbl.Layout(gtx)
		}),
		layout.Rigid(layout.Spacer{Height: unit.Dp(2)}.Layout),
		// 列表本体：Flexed 吃满剩余高度，滚动交给 material.List
		layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
			return material.List(th, &s.groupMenu).Layout(gtx, len(s.groups),
				func(gtx layout.Context, i int) layout.Dimensions {
					name := s.groups[i]
					cur := name == s.curGroup
					mark := "○"
					if cur {
						mark = "●"
					}
					// row 是「这一行长什么样」，不含底色；选中态由下面分支铺底
					row := func(gtx layout.Context) layout.Dimensions {
						// 截断到 22 个字符：下拉区宽度有限，组名太长会把它撑出面板
						l := material.Body1(th, mark+"  "+truncateRunes(displayName(name), 22))
						l.MaxLines = 1
						l.Truncator = "…"
						if cur {
							// 当前组：深蓝字（配下面的浅蓝底）
							l.Color = accentFg
						}
						// 上下各 5dp：条目之间留白，点击目标更大，也不会挤成一片
						return layout.Inset{Top: unit.Dp(5), Bottom: unit.Dp(5), Left: unit.Dp(8)}.
							Layout(gtx, l.Layout)
					}
					// 整行都是点击区域（groupItems[i] 由 syncBtns 保证存在）
					return s.groupItems[i].Layout(gtx, func(gtx layout.Context) layout.Dimensions {
						if cur {
							return bgFill(gtx, accentBg, row)
						}
						return row(gtx)
					})
				})
		}),
	)
}

// layoutNodes 是节点列表：当前组下所有可选节点，点一下就切过去。
//
// 三种状态：
//
//	还没选组（curGroup == ""）→ 提示「点上方代理组」
//	选过组但组里没节点      → 提示「该组没有可选节点」
//	有节点                  → 可滚动的列表
//
// 最后一种情况里，列表直接作为返回值（外面没有再包一层 Flex）：
// 因为 layoutPickArea 已经给了它确定的高度（Flexed），material.List 会自己在这块
// 高度里滚动。多包一层反而容易把高度算错。
func (s *guiState) layoutNodes(gtx layout.Context) layout.Dimensions {
	th := s.th
	if s.curGroup == "" {
		return layout.UniformInset(unit.Dp(4)).Layout(gtx,
			material.Caption(th, "（点上方代理组，加载该组节点）").Layout)
	}
	if len(s.nodes) == 0 {
		return layout.UniformInset(unit.Dp(4)).Layout(gtx,
			material.Caption(th, "该组没有可选节点").Layout)
	}
	return material.List(th, &s.nodeList).Layout(gtx, len(s.nodes),
		func(gtx layout.Context, i int) layout.Dimensions {
			// 当前节点：浅蓝底 + 深蓝字 + 实心圆点。
			// 节点列表长达两三百条，光靠「●」一个小符号滚动时很容易错过，
			// 底色能让「现在用的是哪个」在滚动中一眼可见。
			cur := i == s.curNode
			mark := "○"
			if cur {
				mark = "●"
			}
			// row：这一行的文字外观（不含底色）。
			// 节点名同样过 displayName：内部仍是原名，只是显示时剔除 emoji。
			row := func(gtx layout.Context) layout.Dimensions {
				l := material.Body2(th, mark+" "+displayName(s.nodes[i]))
				l.MaxLines = 1
				l.Truncator = "…"
				if cur {
					l.Color = accentFg
				}
				return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(4), Left: unit.Dp(6)}.
					Layout(gtx, l.Layout)
			}
			if cur {
				return s.nodeBtns[i].Layout(gtx, func(gtx layout.Context) layout.Dimensions {
					return bgFill(gtx, accentBg, row)
				})
			}
			return s.nodeBtns[i].Layout(gtx, row)
		})
}

// layoutLogs 是底部日志区：标题 + 条数 + 清空按钮 + 可滚动的日志列表。
//
// 倒序显示（最新一条在最上面）：日志是「边操作边追加」的，
// 用户关心的是刚发生了什么；正序排的话每次都要滚到底才能看到结果。
func (s *guiState) layoutLogs(gtx layout.Context) layout.Dimensions {
	th := s.th
	return layout.Inset{Left: unit.Dp(16), Right: unit.Dp(16), Bottom: unit.Dp(8)}.
		Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			return layout.Flex{Axis: layout.Vertical}.Layout(gtx,
				// 标题行：标题在左，清空按钮在右（靠 fill 把按钮推到行尾）
				layout.Rigid(func(gtx layout.Context) layout.Dimensions {
					return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
						layout.Rigid(material.Body2(th, fmt.Sprintf("运行日志 (%d)", len(s.logs))).Layout),
						layout.Flexed(1, fill),
						layout.Rigid(btnSized(th, &s.clearBtn, "清空", btnWS, btnHS)),
					)
				}),
				layout.Rigid(layout.Spacer{Height: unit.Dp(4)}.Layout),
				layout.Flexed(1, func(gtx layout.Context) layout.Dimensions {
					if len(s.logs) == 0 {
						return material.Caption(th, "（暂无日志）").Layout(gtx)
					}
					return material.List(th, &s.logList).Layout(gtx, len(s.logs),
						func(gtx layout.Context, i int) layout.Dimensions {
							// 倒序：最新一条在最上面，不用手动往下滚。
							// 索引换算：i=0 取最后一条（len-1），i=1 取倒数第二条……
							// 日志里同样剔除 emoji：组名/节点名常带图标，
							// 在等宽小字里变成「□」会把整行读乱。
							line := displayName(s.logs[len(s.logs)-1-i])
							return layout.Inset{Bottom: unit.Dp(2)}.Layout(gtx,
								material.Caption(th, line).Layout)
						})
				}),
			)
		})
}

// layoutStatus 是最底部状态栏：当前任务 + 设备数 + 选中设备。
//
// 这一行的作用是把「工具现在在干什么」摊在明面上：
// 任务槽同时只允许一个任务，卡住时用户能从这里看出是哪个任务还没结束。
func (s *guiState) layoutStatus(gtx layout.Context) layout.Dimensions {
	th := s.th
	txt := "空闲"
	if s.busy != opNone {
		// taskOp.String() 把枚举翻译成中文（扫描设备 / 刷新流量 …）
		txt = "正在执行：" + s.busy.String()
	}
	// 用四个空格分隔，比画分隔符轻，也省掉额外的布局节点
	txt += fmt.Sprintf("    设备 %d 台", len(s.devices))
	if ip := s.selectedIP(); ip != "" {
		txt += "    选中 " + ip
	}
	return layout.Inset{Top: unit.Dp(4), Bottom: unit.Dp(10), Left: unit.Dp(16), Right: unit.Dp(16)}.
		Layout(gtx, material.Caption(th, txt).Layout)
}

// fill 是「弹性占位」：吃掉 Flex 分给它的空间，把后面的控件推到行尾。
//
// 必须知道的原理：Gio 的 Flex 是按子项「返回的 Dimensions」推进游标的，
// 不是按分配到的约束。所以弹性占位不能直接 return layout.Dimensions{} ——
// 那会报 0 宽，后面的控件立刻贴上来（曾出现「清空」挤在「运行日志」右边）。
// Flexed 子项拿到的约束是 min == max == 分到的空间，返回 Constraints.Min 才是正确尺寸。
//
// 一句话记法：Flexed 子项要「如实报告自己占了多大」，而不是报告 0 让框架去猜。
func fill(gtx layout.Context) layout.Dimensions {
	return layout.Dimensions{Size: gtx.Constraints.Min}
}

// gap 是横向控件之间的固定间距（8dp）。
//
// 抽成函数是为了统一：手写 Spacer 时容易出现有的地方 6dp、有的 10dp，
// 一排按钮看过去间距不齐会很明显。想整体调整间距只改这一处。
func gap() layout.FlexChild {
	return layout.Rigid(layout.Spacer{Width: unit.Dp(8)}.Layout)
}

// btnSized 生成一个固定宽高的 Material 按钮。
//
// 参数：
//
//	th    —— 主题（决定配色、字号）
//	c     —— 这个按钮的 Clickable（必须长期存活，通常挂在 guiState 上）
//	label —— 按钮文字
//	wdp/hdp —— 宽高，单位 dp
//
// 原理：gtx.Constraints = layout.Exact(...) 把可用空间收缩成一个定值，
// material.Button 内部会让背景填满这个约束，于是所有按钮一样大。
// 注意 dp → px 的换算是 gtx.Dp(unit.Dp(...))，直接乘固定系数在
// 高 DPI 屏（125% / 150% 缩放）上会得到模糊或错位的尺寸。
func btnSized(th *material.Theme, c *widget.Clickable, label string, wdp, hdp float32) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(unit.Dp(wdp)), gtx.Dp(unit.Dp(hdp))))
		return material.Button(th, c, label).Layout(gtx)
	}
}

// btnSizedEx 和 btnSized 一样钉死尺寸，但可以指定底色和文字色。
//
// 用途：把「当前生效的那一项」标出来。material.Button 默认只有一种中性蓝底，
// 想表达「rule 正在生效」只能改文案（比如加个 ·），既不好看也不好对齐；
// 整块换成浅灰底 + 深灰字（非当前项），当前项保持蓝底，扫一眼就知道选中的是哪个。
//
// 参数：bg/fg —— 传 color.NRGBA{} 零值（A == 0）时退回 material 默认外观，
// 等价于 btnSized。这样调用方可以用「零值 = 默认」的写法，不用分两个函数调。
func btnSizedEx(th *material.Theme, c *widget.Clickable, label string, wdp, hdp float32, bg, fg color.NRGBA) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		gtx.Constraints = layout.Exact(image.Pt(gtx.Dp(unit.Dp(wdp)), gtx.Dp(unit.Dp(hdp))))
		b := material.Button(th, c, label)
		if bg.A != 0 { // A == 0 表示「没指定颜色」，保持默认
			b.Background, b.Color = bg, fg
		}
		return b.Layout(gtx)
	}
}

// bgFill 给一段内容铺一层底色（用于标出列表里当前选中/正在使用的那一行）。
//
// 参数：
//
//	c —— 底色；w —— 要铺底的内容。
//
// 原理：先用 op.Record 把内容的绘制指令录进一段宏（此时还没真正落屏），
// 再按内容的最终尺寸铺色，最后 call.Add 把内容重放到颜色「之上」。
// 顺序不能反 —— 先画内容再盖底色，文字就被底色涂掉了。
// 和 card 是同一套手法，区别只在形状：这里是直角矩形，card 是圆角。
func bgFill(gtx layout.Context, c color.NRGBA, w layout.Widget) layout.Dimensions {
	m := op.Record(gtx.Ops) // 开始录制
	dim := w(gtx)           // 先跑一遍内容，拿到它实际占多大
	call := m.Stop()        // 结束录制，得到一段可重放的宏
	// 按内容的尺寸铺底色（此时内容还没画，所以底色在下层）
	paint.FillShape(gtx.Ops, c, clip.Rect{Max: dim.Size}.Op())
	call.Add(gtx.Ops) // 再把内容重放到上面
	return dim
}

// hline 画一条 1dp 的浅灰横向分隔线，宽度自动取当前可用宽度。
//
// 作用：表头和表体之间、详情区各块之间加一条细线，比单纯加大间距更容易
// 划出「这是两段内容」的边界，尤其在浅色卡片里。
// 不用 material 的 Divider：Gio 0.10.3 没有这个组件，自己画两行更直接。
func hline(gtx layout.Context) layout.Dimensions {
	h := gtx.Dp(unit.Dp(1))    // 线高 1dp（高 DPI 下可能是 2px，这是对的）
	w := gtx.Constraints.Max.X // 线宽 = 当前可用宽度，不用调用方传参
	paint.FillShape(gtx.Ops, cardBorder, clip.Rect{Max: image.Pt(w, h)}.Op())
	return layout.Dimensions{Size: image.Pt(w, h)} // 如实报告占位，供 Flex 推进游标
}

// btn 是标准尺寸按钮（工具栏、订阅行统一用它）。
//
// 存在意义只有一条：把「标准尺寸」这件事收口。
// 以后要统一调整工具栏按钮大小，只改 btnW/btnH，不用翻遍所有调用点。
func btn(th *material.Theme, c *widget.Clickable, label string) layout.Widget {
	return btnSized(th, c, label, btnW, btnH)
}

// cell2 / cell1 是表格里的一格文字：强制单行，超出列宽用省略号。
//
// 原理：material.Label 默认会自动换行，只要某个 IP 或版本号长一点，
// 那一行就会被折成两行、整行高度变高，上下行立刻错位。
// MaxLines=1 + Truncator 才能保证每行高度恒定 —— 这是「固定列宽」方案能成立的
// 另一半：宽度固定 + 高度固定，表格才不会随内容抖动。
//
// 两个字号的分工：
//
//	cell2（Body2，14sp）—— 列表行、次要信息（代理组下拉、实时速率）
//	cell1（Body1，16sp）—— 关键数值（详情区的累计流量）
func cell2(th *material.Theme, txt string) layout.Widget {
	l := material.Body2(th, txt)
	l.MaxLines = 1
	l.Truncator = "…"
	return l.Layout
}

func cell1(th *material.Theme, txt string) layout.Widget {
	l := material.Body1(th, txt)
	l.MaxLines = 1
	l.Truncator = "…"
	return l.Layout
}

// fixedCell 把内容限制在固定宽度内，用于表格化的列。
//
// 参数：wdp —— 这一列的宽度（dp）；w —— 单元格内容。
//
// 原理：只改约束的 X 方向（Min.X = Max.X = 宽度），Y 方向不动，
// 这样高度还是由内容决定，宽度被钉死 —— 正是表格单元格想要的行为。
// 让每一行的「版本」「模式」「流量」都从同一个 x 坐标开始，
// 缺值时会用 "-" 占位，整列不会因为某行没数据而错位。
func fixedCell(wdp float32, w layout.Widget) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		px := gtx.Dp(unit.Dp(wdp))
		gtx.Constraints.Min.X, gtx.Constraints.Max.X = px, px
		return w(gtx)
	}
}

// card 在内容背后画一块圆角浅灰底，把一组信息收成一个视觉整体。
//
// 参数：w —— 卡片里的内容（这里会自动加 10dp 内边距）。
//
// 原理：先用 op.Record 把内容的绘制指令录进一段宏（此时还没落屏），
// 再在同一个坐标位置铺底色，最后 call.Add 把内容重放到颜色之上。
// 顺序不能反 —— 先画内容再盖底色，文字就被底色涂掉了。
//
// 注意这几件事的先后关系：
//  1. 录制时必须先跑一遍内容（layout.UniformInset().Layout(gtx, w)），
//     否则拿不到内容的最终尺寸，圆角矩形就不知道该画多大；
//  2. 铺色用的是 dim.Size，所以内边距 10dp 是在铺色之前就加进去的 ——
//     卡片看起来「托住」了内容，就是因为底色盖的是含内边距的那一圈。
func card(gtx layout.Context, w layout.Widget) layout.Dimensions {
	m := op.Record(gtx.Ops)
	dim := layout.UniformInset(unit.Dp(10)).Layout(gtx, w)
	call := m.Stop()

	// 圆角 6dp：比 2dp 柔和、比 12dp 克制，浅色小卡片上用 6 最稳
	r := clip.RRect{
		Rect: image.Rectangle{Max: dim.Size},
		SE:   gtx.Dp(unit.Dp(6)), SW: gtx.Dp(unit.Dp(6)),
		NW: gtx.Dp(unit.Dp(6)), NE: gtx.Dp(unit.Dp(6)),
	}
	paint.FillShape(gtx.Ops, cardBg, r.Op(gtx.Ops))
	call.Add(gtx.Ops) // 内容重放到底色之上
	return dim
}

// chip 是一个小圆角标签，用于「正常 / 有错误」这类单词语义。
//
// 参数：txt —— 文字；bg/fg —— 底色与文字色（由调用方按语义选，比如绿/红）。
//
// 作用：把状态从正文里拎出来，靠底色区分轻重，不必写「[正常]」这种括号。
// 和 card 同一套 Record → 铺色 → 重放的手法，只是形状半径不同（胶囊形）。
func chip(th *material.Theme, txt string, bg, fg color.NRGBA) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		m := op.Record(gtx.Ops)
		// 左右各 8dp、上下各 2dp：横向留白让胶囊有「胖」的感觉，
		// 纵向只留 2dp 是为了和同一行的 IP 文字视觉高度对齐。
		dim := layout.Inset{
			Top: unit.Dp(2), Bottom: unit.Dp(2),
			Left: unit.Dp(8), Right: unit.Dp(8),
		}.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
			l := material.Label(th, unit.Sp(12), txt) // 12sp：比正文小一号，不抢注意力
			l.Color = fg
			l.MaxLines = 1 // 单行，状态词不会被折成两行
			return l.Layout(gtx)
		})
		call := m.Stop()

		// 半径取「半高」就得到胶囊形：2dp 内边距 + 12sp 文字的行高大约 18dp。
		r := clip.RRect{
			Rect: image.Rectangle{Max: dim.Size},
			SE:   gtx.Dp(unit.Dp(9)), SW: gtx.Dp(unit.Dp(9)),
			NW: gtx.Dp(unit.Dp(9)), NE: gtx.Dp(unit.Dp(9)),
		}
		paint.FillShape(gtx.Ops, bg, r.Op(gtx.Ops))
		call.Add(gtx.Ops)
		return dim
	}
}

// field 是「标签 + 值」的一格（详情卡片里「版本 v1.19.33」就是一格）。
//
// 标签用 labelCol 定宽，值吃掉剩余宽度并单行截断 —— 这样上下两行的值
// 都从同一个 x 坐标开始，长文本（比如一长串错误信息）也不会把旁边的格挤走。
func field(th *material.Theme, label, value string) layout.Widget {
	return func(gtx layout.Context) layout.Dimensions {
		return layout.Flex{Axis: layout.Horizontal, Alignment: layout.Middle}.Layout(gtx,
			layout.Rigid(fixedCell(labelCol, material.Caption(th, label).Layout)),
			// Flexed(1)：值占满这一格剩下的宽度；超长由 cell1 截断
			layout.Flexed(1, cell1(th, value)),
		)
	}
}

// dash 空值时显示短横线，避免界面上出现空白的「版本 　模式 」。
//
// 返回 "-" 而不是 ""：空字符串会让那一格看起来像「没渲染出来」，
// 而 "-" 明确表达「这一项还没有数据」，也保持了列宽（固定列宽方案依赖有字符）。
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// mbValue 把字节数换算成 MB 数值字符串，不带单位。
//
// 参数：b —— 字节数（来自 Clash /traffic 的 UpTotal / DownTotal）。
// 返回值：形如 "692.5" 的字符串，保留一位小数。
//
// 为什么不留单位：列表里三列都写「MB」会重复三遍、挤占列宽；
// 单位统一提到表头（上传↑(MB) / 下载↓(MB) / 总(MB)），单元格只留数字，
// 纵向读下来小数点位置一致，容易比对。
// 为什么用 1024 而不是 1000：Clash 内核内部按 1024 进位算 KB/MB，
// 用 1000 会和客户端显示的数字对不上（差 5%）。
// 保留一位小数：手机/家宽累计动辄几百 MB，整数位足够表达量级。
func mbValue(b int64) string {
	return fmt.Sprintf("%.1f", float64(b)/(1024*1024))
}

// trafficCells 返回列表三列的值：上传 / 下载 / 总。
//
// 参数：d —— 一台设备的数据（可能还没刷过流量，此时 HasTraffic 为 false）。
// 返回值：三个已经格式化好的字符串，缺数据时都是 "-"。
//
// 取值说明（容易踩错的一点）：
// 用 UpTotal/DownTotal（累计字节）而不是 Up/Down（实时字节每秒）。
// 实时值换算成 MB 基本全是 0.0（26 KB/s ≈ 0.02 MB），三列会变成一排 0.0，
// 看不出任何差异；累计值才有对比意义。
// 「总」= 累计上传 + 累计下载，即这台设备跑过的总流量。
//
// 为什么用 HasTraffic 而不是判断数值是否为 0：
// 0 是合法的（设备刚重启、一点流量都没跑），不能当成「没数据」；
// 用单独的布尔位区分「没查过」和「查过但确实是 0」。
func trafficCells(d deviceUpdate) (up, down, tot string) {
	if !d.HasTraffic {
		return "-", "-", "-"
	}
	t := d.Traffic
	return mbValue(t.UpTotal), mbValue(t.DownTotal), mbValue(t.UpTotal + t.DownTotal)
}

// trafficRate 详情区的实时速率（当前每秒上传/下载多少）。
//
// 这里仍按自适应单位（KB/s、MB/s）显示：速率是「每秒多少字节」，
// 统一按 MB 会全变成 0.0，反而丢信息。带 /s 后缀标明是速率而非累计量。
func trafficRate(d deviceUpdate) string {
	if !d.HasTraffic {
		return "-"
	}
	// ↑ 上传、↓ 下载，两个箭头和列表表头用的是同一套符号，避免记忆负担
	return fmt.Sprintf("↑%s/s   ↓%s/s", bytesText(d.Traffic.Up), bytesText(d.Traffic.Down))
}

// displayName 把名称处理成「可以显示」的样子：去掉 emoji。
//
// 参数：s —— 原始名称（代理组名或节点名）。
// 返回值：剔除 emoji 后的名称（已去首尾空格）。
//
// 为什么需要：Clash 的代理组和节点名普遍带图标和国旗 —— "Ⓜ️ 微软服务"、
// "🚧 广告过滤"、"🇺🇸 美国-洛杉矶 01"。这些字符要靠 emoji 字体渲染，
// 而 Gio 走的是系统「文字字体」回退，拿不到 emoji 字形，屏幕上会变成
// 一块块「□」豆腐块，比不显示还乱。
//
// 注意只处理「显示」：内部仍用原始名字，因为切节点、组名比对、POST 给内核的
// 都必须是原名，改了就对不上（0x20E3 之类的组合符更是如此）。
//
// 用的是一段段 Unicode 区间的白名单过滤，而不是正则：
// 这里只需要「排除几个区间」，手写 range 判断比编译正则更快，也不引入额外依赖。
func displayName(s string) string {
	var b strings.Builder
	for _, r := range s { // range string 会按 rune 迭代，天然处理多字节字符
		switch {
		case r >= 0x1F000 && r <= 0x1FAFF: // emoji 主体（含国旗、图标、补充符号）
			continue
		case r >= 0x2600 && r <= 0x27BF: // 杂项符号、装饰符号（⚡⛔✅…）
			continue
		case r >= 0x2B00 && r <= 0x2BFF: // 箭头类符号（⬆⭕…）
			continue
		case r == 0xFE0E || r == 0xFE0F || r == 0x200D: // 变体选择符、零宽连接符
			// 这三个是「修饰符」不是独立字符，留着只会变成不可见乱码
			continue
		}
		b.WriteRune(r)
	}
	// 去掉 emoji 后常留下多余的空格（"Ⓜ️ 微软服务" → " 微软服务"），统一清理
	return strings.TrimSpace(b.String())
}

// truncateRunes 按字符数截断，超长时用省略号收尾。
//
// 参数：s —— 原字符串；n —— 最多保留几个字符（含省略号）。
// 返回值：截断后的字符串。
//
// 注意用 []rune 而不是 len(s)/s[:n]：中文和 emoji 是多字节，
// 按字节切片会把字符切成半个，显示成乱码。
// 截断时留 n-1 个字符 + 一个「…」，保证总长度不超过 n。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s // 没超长就原样返回，避免无意义地重建字符串
	}
	return string(r[:n-1]) + "…"
}

// bytesText 把字节数转成人类可读的单位。
//
// 参数：b —— 字节数（int64）。
// 返回值：形如 "26.0 KB"、"1.2 MB"、"3.4 GB" 的字符串。
//
// 原理：Traffic 里的字段都是 int64 字节数，直接显示会是一串很长的数字，
// 换算成 KB/MB/GB 才能一眼看出用了多少。
//
// 实现细节：先把 b/1024 当作「KB 数」，再循环除以 1024 直到小于 1024，
// exp 记录除了几次 —— 它同时就是 "KMGTPE" 里的下标。
// 示例：b = 1048576 → b/1024 = 1024（>= 1024，再除一次）→ div=1MB，exp=1 → "1.0 MB"。
func bytesText(b int64) string {
	const unit = 1024
	if b < unit {
		// 小于 1KB 就按字节显示，且不加小数（"512 B" 比 "512.0 B" 自然）
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	// "KMGTPE"[exp] 取对应的单位字母：exp=0→K，1→M，2→G，3→T…
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
