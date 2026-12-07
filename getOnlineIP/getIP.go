package getOnlineIP

import (
	"clashControlApp/config"
	"encoding/binary" // 大端字节序 <-> 整数互转，用于遍历 IP 地址
	"fmt"             // 字符串格式化（把 uint32 还原成 IP 字符串）
	"net"             // 网络连接、IP 解析
	"sort"            // 对结果切片排序
	"strconv"
	"sync" // 并发同步：WaitGroup（等待所有 goroutine 结束）
	"time" // 时间常量：time.Millisecond（连接超时用）
)

// getOnlineIP 获取在线IP地址
// 功能：自动探测本机所在的 /24 网段，找出网段内所有
// 监听 9097 端口（Clash 外部控制接口）的设备，返回它们的 IP 列表。
// 原理概述：
// 1. getLocalIP()  通过 UDP 探测拿到本机局域网 IP；
// 2. checkIP()     用 TCP 连接探测某个 IP 的 9097 端口是否开放；
// 3. GetOnlineIP() 并发扫描整个网段（每个 IP 一个 goroutine），
// 4. 通过 channel 收集在线的 IP，最后按数值排序返回。

// dialer 复用同一个连接器，避免每次探测都新建一个（Dial 已自带 TIMEOUT 超时）。
// 相比每次调用 net.DialTimeout（内部会 new 一个 Dialer），包级复用更省分配、也更统一。
var dialer = net.Dialer{
	Timeout: time.Duration(config.LocalConfig.NetTimeout) * time.Millisecond, // 连接超时
}

// getLocalIP 获取本机的局域网 IP 地址。
// 技巧说明：这里用 UDP 的 Dial 而不是 TCP。
//   - UDP 的 connect 是「本地操作」，不会真正发送任何数据包、也不会握手；
//   - 它只是让操作系统内核「选定一条到达 8.8.8.8 的路由」，
//     从而确定本机用哪块网卡（哪个源 IP）对外通信；
//   - 8.8.8.8 是公网地址，路由必然走默认网关出外网，
//     所以内核选中的一定是「对外主网卡」，而不是回环/虚拟网卡。
//
// 返回值：本机局域网 IP（如 "10.10.60.88"）；失败时返回空字符串。
func getLocalIP() string {
	// 建立 UDP 连接（不发包，只触发内核选路由）
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	// defer 用匿名函数包一层：因为 conn.Close() 会返回 error，
	// 直接 defer conn.Close() 会触发 IDE 的「未处理错误」告警，
	// 用 _ = 显式忽略即可消除告警。
	defer func() {
		_ = conn.Close()
	}()
	// LocalAddr() 返回接口类型 net.Addr，需要类型断言成 *net.UDPAddr，
	// 才能取到 .IP 字段；.String() 把它转成 "10.10.60.88" 形式。
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

// checkIP 探测某个 IP 的 PORT 端口是否开放（是否在线）。
//
// 参数：ipCache —— 要探测的 IP 地址，如 "10.10.60.88"。
// 返回值：端口开放则返回原 IP 字符串；不通则返回空字符串。
//
// 判断依据：TCP 三次握手能建立 = 端口开放。
//   - 目标在线且端口监听 → 连接成功 → 返回 IP；
//   - 目标离线或端口关闭 → 连接失败（超时/拒绝）→ 返回 ""。
func checkIP(ipCache string) string {
	// 拼接目标地址："10.10.60.88" + ":" + "9097" -> "10.10.60.88:9097"
	// 用全局 dialer 发起 TCP 连接（超时已在 dialer 里固定为 TIMEOUT）。
	conn, err := dialer.Dial("tcp", ipCache+":"+strconv.Itoa(config.LocalConfig.ClashPort))
	if err != nil {
		// 连不上 = 端口没开（或目标不存在），返回空串表示「不在线」
		return ""
	}
	// 连上了，说明端口开放。这里只做探测、不交换数据，所以立刻关闭。
	defer func() {
		_ = conn.Close()
	}()
	// 返回这个 IP，表示「在线」
	return ipCache
}

// GetOnlineIP 扫描本机所在的 /24 网段，返回所有在线（9097 端口开放）的 IP 列表。
//
// 执行流程：
//  1. 用 getLocalIP() 拿到本机 IP，拼成 "本机IP/24" 的 CIDR；
//  2. 解析出网段的网络地址和子网掩码；
//  3. 遍历网段内所有主机 IP（排除网络地址和广播地址），
//     每个 IP 启动一个 goroutine 并发探测；
//  4. goroutine 把在线结果发到 channel，主 goroutine 收集；
//  5. 按 IP 数值从小到大排序后返回。
//
// 返回值：在线 IP 切片，如 ["10.10.60.88", "10.10.60.141"]；出错返回 nil。
func GetOnlineIP() []string {
	// ParseCIDR 把 "10.10.60.88/24" 解析成网段。
	// 注意它返回两个值：
	//   - 第 1 个返回值（这里用 _ 忽略）是「原始传入的 IP」，即 10.10.60.88；
	//   - 第 2 个 ipNet 才是网段对象，ipNet.IP 是「网络地址」10.10.60.0。
	// 遍历网段必须用 ipNet.IP，不能用第 1 个返回值（那是原始 IP，不是网络地址）。
	_, ipNet, err := net.ParseCIDR(getLocalIP() + "/24")
	if err != nil {
		return nil
	}

	// To4() 把 IP 转成 4 字节的 IPv4 形式；如果不是 IPv4（比如 IPv6）会返回 nil。
	ip4 := ipNet.IP.To4() // 取网络地址（10.10.60.0），不是原始 IP
	if ip4 == nil {       // 非 IPv4 网段，本功能不支持，直接退出
		return nil
	}

	// 把网络地址和掩码都转成 uint32 整数，方便用加法遍历 IP。
	// 例如：10.10.60.0 -> 0x0A0A3C00；255.255.255.0 -> 0xFFFFFF00。
	start := binary.BigEndian.Uint32(ip4)
	mask := binary.BigEndian.Uint32(ipNet.Mask)

	// resultCh 是带 256 缓冲的结果通道：
	//   - goroutine 把在线的 IP 发进来；
	//   - 缓冲 256 足够容纳 /24 网段最多 254 个结果，发送时不会因缓冲满而阻塞。
	resultCh := make(chan string, 256)
	var wg sync.WaitGroup // 用于等待所有 goroutine 结束

	// 遍历网段内所有主机 IP。
	// 范围推导：start 是网络地址(末尾为 0)，start+(^mask) 是广播地址(末尾为 255)。
	//   - ^mask 是掩码按位取反：/24 时 0xFFFFFF00 -> 0x000000FF = 255；
	//   - 循环从 start+1 开始（跳过网络地址 .0），
	//     到 i < start+255 结束（即 .1 ~ .254，共 254 个，跳过广播地址 .255）。
	for i := start + 1; i < start+(^mask); i++ {
		// 把 uint32 整数还原成 IP 字符串：
		// 依次取出第 1~4 个字节，拼成 "10.10.60.x"。
		// 例：i = 0x0A0A3C58 -> byte(i>>24)=10, byte(i>>16)=10, byte(i>>8)=60, byte(i)=88 -> "10.10.60.88"。
		ipStr := fmt.Sprintf("%d.%d.%d.%d", byte(i>>24), byte(i>>16), byte(i>>8), byte(i))

		wg.Add(1) // 计数器 +1，登记一个新 goroutine
		go func(s string) {
			defer wg.Done() // goroutine 结束时计数器 -1
			// 探测这个 IP；在线（返回非空）就把结果发到 channel
			if r := checkIP(s); r != "" {
				resultCh <- r
			}
		}(ipStr) // 用参数 s 传入 ipStr，而不是让闭包直接捕获循环变量 i，
		// 这是为了避免「闭包捕获循环变量」的经典陷阱（所有 goroutine 可能读到同一个 i）。
	}

	// 关键：必须单独起一个 goroutine 来「等待 + 关闭通道」。
	//   - 如果直接在主 goroutine 里 wg.Wait()，主 goroutine 会卡住等待，
	//     而子 goroutine 在 resultCh <- r 时又可能因缓冲满而阻塞，互相等待导致死锁；
	//   - 拆到独立 goroutine 后，主 goroutine 可以继续往下「边收边等」。
	go func() {
		wg.Wait()       // 等所有子 goroutine 都 Done
		close(resultCh) // 全部发完后关闭通道
	}()

	// 从通道收所有结果。
	// for range 会一直读，直到通道被 close 才退出，所以不会漏、也不会卡死。
	var online []string
	for r := range resultCh {
		online = append(online, r)
	}

	// 按 IP 数值从小到大排序。
	// 不能直接用字符串排序（"10.10.60.141" 会排在 "10.10.60.88" 前面，
	// 因为字符 '1' < '8'），所以要把 IP 转成 uint32 按数值比较。

	//
	// 这里先「预解析」一次：把每个 IP 转成 (字符串, 整数) 对，
	// 避免在 sort 的比较函数里反复调用 ParseIP ——
	// 比较函数会被调用 O(n log n) 次，结果多时重复解析的开销会累积。
	type ipNum struct {
		ipString string // IP 字符串
		nInt     uint32 // 对应的整数，用于比较大小
	}
	nums := make([]ipNum, len(online))
	for index, ipString := range online {
		nums[index] = ipNum{ipString, binary.BigEndian.Uint32(net.ParseIP(ipString).To4())}
	}
	sort.Slice(nums, func(a, b int) bool { return nums[a].nInt < nums[b].nInt })
	for index, ipString := range nums {
		online[index] = ipString.ipString
	}
	return online
}
