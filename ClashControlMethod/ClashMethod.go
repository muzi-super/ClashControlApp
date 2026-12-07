package ClashControlMethod

import (
	"bufio"
	"bytes"
	"clashControlApp/config"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// 默认请求头
var defaultHeaders = map[string]string{
	"Content-Type":  "application/json",
	"Authorization": "Bearer " + config.LocalConfig.ClashSecret,
}

// lanTransport 访问局域网设备专用的传输层，显式禁用代理。
//
// 为什么必须禁用：Go 的 http.DefaultTransport 默认用 ProxyFromEnvironment，
// 只要系统里有 HTTP_PROXY / HTTPS_PROXY，连 10.x / 192.168.x 这种内网地址
// 也会被塞进代理。而代理会用「它自己的」鉴权规则拒绝请求，返回
// 401 {"message":"Unauthorized"} —— 症状就是查流量时好时坏、大量失败，
// 但用 curl 直连又完全正常（curl 的 -x 需显式指定才走代理）。
// 控制接口的目标永远是局域网设备，所以这里固定 Proxy: nil。
var lanTransport = &http.Transport{
	Proxy: nil,
	DialContext: (&net.Dialer{
		Timeout:   3 * time.Second, // 连接建立上限（局域网里通常 1ms 级）
		KeepAlive: 30 * time.Second,
	}).DialContext,
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 4,
	IdleConnTimeout:     90 * time.Second,
}

// streamClient 流式接口专用客户端
// /logs /traffic 流式接口在无数据时可能长时间不返回响应头
// 若用带 Timeout 的 client 会在「等待响应头」阶段就超时报错
// 所以用不带超时的 client, 改由 context 控制读取时长
var streamClient = &http.Client{Transport: lanTransport}

// ClashController Clash 外部控制客户端
type ClashController struct {
	base   string
	secret string
	client *http.Client
}

func NewClashController(host string, port int, secret string) *ClashController {
	return &ClashController{
		base:   fmt.Sprintf("http://%s:%d", host, port),
		secret: secret,
		client: &http.Client{
			Timeout:   time.Duration(config.LocalConfig.Timeout) * time.Millisecond,
			Transport: lanTransport, // 局域网直连，不走系统代理
		},
	}
}

// setHeaders 给请求设置默认头（Content-Type + Authorization）；
// secret 为空时去掉鉴权头。所有请求共用，避免重复代码。
func (c *ClashController) setHeaders(req *http.Request) {
	for k, v := range defaultHeaders {
		req.Header.Set(k, v)
	}
	if c.secret == "" {
		req.Header.Del("Authorization")
	}
}

// request 内部通用请求（对应 Python 的 _request）。
// 流程：拼接 URL → 序列化 body → 发请求带鉴权 → 读响应解析 JSON。
func (c *ClashController) request(method, path string, data any) (any, error) {
	urlStr := c.base + path

	var body io.Reader
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}

	req, err := http.NewRequest(method, urlStr, body)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	// 检查 HTTP 状态码：非 2xx 视为失败（如 400 配置无效、401 鉴权失败）
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(raw))
	}

	// 空响应体（如 204 No Content）返回 nil
	if len(raw) == 0 {
		return nil, nil
	}

	var result any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// streamRequest 发起流式接口请求（/logs、/traffic），由 context 控制读取时长。
// 返回响应体和 cancel；调用方负责 Close body 和调用 cancel。
func (c *ClashController) streamRequest(path string, timeout time.Duration) (*http.Response, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)

	req, err := http.NewRequestWithContext(ctx, "GET", c.base+path, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	c.setHeaders(req)

	resp, err := streamClient.Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return resp, cancel, nil
}

// streamTimeout 返回流式接口的等待时长。
// 原理：/traffic 和 /logs 是 SSE 长连接，服务器不是「请求即返回」，
// 而是等有数据要推时才发响应头：
//   - /traffic 约每 1 秒推一条流量快照（实测首字节 ~1.01s）；
//   - /logs 只在产生日志事件时才推，设备空闲时可能长时间没有任何数据。
//
// 所以普通请求用的 Timeout（默认 200ms，够等一个普通响应）拿来等推送必然超时。
// 这里给一个更长的兜底时长；STREAM_TIMEOUT 配置大于 0 时以配置为准，
// 这样想调长调短都不必改代码。
func streamTimeout(fallback time.Duration) time.Duration {
	if ms := config.LocalConfig.StreamTimeout; ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return fallback
}

// Version 内核版本信息。
type Version struct {
	Meta    bool   `json:"meta"`
	Version string `json:"version"`
}

// String 实现 fmt.Stringer，打印时直接显示版本号（如 "v1.19.32"）。
func (v Version) String() string {
	return v.Version
}

// GetVersion 查内核版本。
func (c *ClashController) GetVersion() (Version, error) {
	result, err := c.request("GET", "/version", nil)
	if err != nil {
		return Version{}, err
	}
	m, ok := result.(map[string]any)
	if !ok {
		return Version{}, fmt.Errorf("unexpected /version response type")
	}
	ver, _ := m["version"].(string)
	meta, _ := m["meta"].(bool)
	return Version{Meta: meta, Version: ver}, nil
}

// ListProxies 列出所有节点（含分组）。
func (c *ClashController) ListProxies() (any, error) {
	return c.request("GET", "/proxies", nil)
}

// ListSelectorGroups 列出所有可切换的节点选择组名（type == Selector），已排序。
func (c *ClashController) ListSelectorGroups() ([]string, error) {
	result, err := c.request("GET", "/proxies", nil)
	if err != nil {
		return nil, err
	}
	m, ok := result.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected /proxies response type")
	}
	proxies, ok := m["proxies"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("unexpected /proxies.proxies field")
	}

	var groups []string
	for name, p := range proxies {
		if pm, ok := p.(map[string]any); ok && pm["type"] == "Selector" {
			groups = append(groups, name)
		}
	}
	sort.Strings(groups) // map 遍历顺序随机，排序保证输出稳定
	return groups, nil
}

// SwitchProxy 切换节点：给选择器组 group 指定节点 node。
func (c *ClashController) SwitchProxy(group, node string) error {
	_, err := c.request("PUT", "/proxies/"+url.PathEscape(group), map[string]string{"name": node})
	return err
}

// SetMode 切换模式：global / rule / direct。
func (c *ClashController) SetMode(mode string) error {
	switch mode {
	case "global", "rule", "direct":
	default:
		return fmt.Errorf("非法模式: %s，可选 global/rule/direct", mode)
	}
	_, err := c.request("PATCH", "/configs", map[string]string{"mode": mode})
	return err
}

// GetMode 查当前模式。
func (c *ClashController) GetMode() (string, error) {
	result, err := c.request("GET", "/configs", nil)
	if err != nil {
		return "", err
	}
	m, ok := result.(map[string]any)
	if !ok {
		return "", fmt.Errorf("unexpected /configs response type")
	}
	mode, _ := m["mode"].(string)
	return mode, nil
}

// GetConnections 查当前所有连接。
func (c *ClashController) GetConnections() (any, error) {
	return c.request("GET", "/connections", nil)
}

// ApplyConfig 应用一份完整配置（下发订阅用）。
// yamlContent 是 Clash 配置的 YAML 明文内容，直接通过 PUT /configs 的 payload 推送。
// 注意：payload 是明文 YAML，不需要 base64 编码（内核会直接解析 payload 为 YAML）。
//
// 生效范围（重要）：
// mihomo 的 PUT /configs 只做 executor.ParseWithBytes → executor.ApplyConfig，
// 全程不写任何文件，改的仅是运行中的内核内存。因此：
//   - 内核重启会按 -f 指定的配置文件重新加载，这里推的配置全部丢失；
//   - 若设备由带界面的客户端（Clash Verge / FlClash / ClashN 等）托管，
//     客户端在启动 / 切换配置 / 更新订阅 / 重载时会用它自己的 profile
//     再次调用本接口，把推送内容整份覆盖。
//
// 即：这是「临时生效」的接口，不是「修改订阅」的接口。
func (c *ClashController) ApplyConfig(yamlContent string) error {
	_, err := c.request("PUT", "/configs", map[string]string{"payload": yamlContent})
	return err
}

// DownloadSubscription 下载订阅并解码，返回明文 YAML，并校验是否为有效 Clash 配置。
// 供「批量推送」复用：下载一次，应用到多台设备。
func DownloadSubscription(subURL string) (string, error) {
	content, err := downloadSubscription(subURL)
	if err != nil {
		return "", err
	}
	content = decodeSubscription(content)

	// 校验内容是否为有效 Clash 配置（必须含 proxies 或 proxy-providers）
	if !strings.Contains(content, "proxies:") && !strings.Contains(content, "proxy-providers:") {
		preview := content
		if len(preview) > 200 {
			preview = preview[:200]
		}
		return "", fmt.Errorf("订阅内容不是有效 Clash 配置，前 200 字节: %s", preview)
	}
	return content, nil
}

// DownloadAndApplySubscription 下载订阅并应用到当前控制器（单台下发）。
func (c *ClashController) DownloadAndApplySubscription(subURL string) error {
	content, err := DownloadSubscription(subURL)
	if err != nil {
		return err
	}
	return c.ApplyConfig(content)
}

// decodeSubscription 尝试把 base64 编码的订阅内容解码成 YAML。
// 兼容标准/URL-safe/无填充等编码，并忽略空白字符。
// 若不是 base64（明文 YAML），原样返回。
func decodeSubscription(content string) string {
	// 去掉所有空白字符（换行、空格、制表符），这些是 base64 解码的干扰
	trimmed := strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', ' ', '\t':
			return -1
		}
		return r
	}, content)

	encodings := []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		if decoded, err := enc.DecodeString(trimmed); err == nil {
			s := string(decoded)
			if strings.Contains(s, "proxies:") || strings.Contains(s, "rules:") {
				return s
			}
		}
	}
	return content // 不是 base64，返回原文
}

// downloadSubscription 下载订阅内容（返回 YAML 文本）。
func downloadSubscription(url string) (string, error) {
	client := &http.Client{Timeout: time.Duration(config.LocalConfig.Timeout) * time.Millisecond}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	// 检查状态码，避免订阅失效时下载到错误页
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("下载订阅失败: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

// Traffic 流量快照（对应 /traffic 接口返回的一条数据）。
// 字段用 int64 而非 float64：json.Unmarshal 到 any 时数字会变 float64，
// 大数字会打印成科学计数法，用 int64 则直接显示整数。
type Traffic struct {
	Up        int64 `json:"up"`        // 实时上行字节
	Down      int64 `json:"down"`      // 实时下行字节
	UpTotal   int64 `json:"upTotal"`   // 累计上行字节
	DownTotal int64 `json:"downTotal"` // 累计下行字节
}

// String 实现 fmt.Stringer，让 fmt.Println(traffic) 显示人类可读的 MB/GB。
func (t Traffic) String() string {
	return fmt.Sprintf("up=%s down=%s upTotal=%s downTotal=%s",
		formatBytes(t.Up), formatBytes(t.Down), formatBytes(t.UpTotal), formatBytes(t.DownTotal))
}

// formatBytes 把字节数格式化成人类可读的 B / KB / MB / GB / TB。
func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}

// GetTraffic 查流量快照（流式，取第一条有效数据）。
//
// 三个必须处理的细节（都是踩过的坑）：
//  1. /traffic 是每秒推送的 SSE，等待时长要用 streamTimeout 而不是普通 Timeout；
//  2. SSE 流可能先发空行（心跳/分隔），只读第一行会拿到空行 → 误判成「流量为 0」，
//     所以循环读，直到读到能解析成 Traffic 的那一行；
//  3. 流式接口原来没检查状态码，遇到 401/403 时响应体是一段错误 JSON，
//     解析失败后同样退化成「零值 + nil error」，界面看起来就是「没有数据」。
//     现在非 2xx 一律返回 error，调用方才能如实显示失败原因。
func (c *ClashController) GetTraffic() (Traffic, error) {
	timeout := streamTimeout(2500 * time.Millisecond)
	resp, cancel, err := c.streamRequest("/traffic", timeout)
	if err != nil {
		return Traffic{}, err
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return Traffic{}, fmt.Errorf("/traffic HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, readErr := reader.ReadBytes('\n')
		line = bytes.TrimSpace(line)
		if len(line) > 0 {
			var t Traffic
			if jsonErr := json.Unmarshal(line, &t); jsonErr == nil {
				return t, nil
			}
			// 不是流量数据（比如错误提示文本），继续等下一行
		}
		if readErr != nil {
			// ctx 到期（SSE 在 timeout 内没推数据）或流被关闭
			return Traffic{}, fmt.Errorf("/traffic 在 %v 内没有收到流量数据", timeout)
		}
	}
}

// GetLogs 查日志（流式，读到 limit 条或超时）。
// 超时时返回空列表而非 error，避免调用方看到「查询失败」。
// 注意：/logs 只在有日志事件时才推送，设备空闲时等满超时也拿不到数据，
// 这属于「没有新日志」而不是「请求失败」，所以不返回 error。
func (c *ClashController) GetLogs(limit int) ([]any, error) {
	resp, cancel, err := c.streamRequest("/logs", streamTimeout(3000*time.Millisecond))
	if err != nil {
		return []any{}, nil // 超时/失败：返回空，不报错
	}
	defer cancel()
	defer func() { _ = resp.Body.Close() }()

	// 鉴权失败、接口不存在这类问题必须报错，否则界面上只会显示「没有日志」，
	// 让人误以为是设备空闲。
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return nil, fmt.Errorf("/logs HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	reader := bufio.NewReader(resp.Body)
	logs := make([]any, 0, limit)
	for i := 0; i < limit; i++ {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			break // ctx 到期或流结束，返回已读到的
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var entry any
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		logs = append(logs, entry)
	}
	return logs, nil
}
