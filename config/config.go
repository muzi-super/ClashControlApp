package config

import (
	"fmt" // 只在「没有 .env 文件」时打一行提示

	"github.com/caarlos0/env/v11" // 结构体 + tag 驱动的环境变量解析器
	"github.com/joho/godotenv"    // 把 .env 文件读进进程环境（不读就只是普通文件）
)

// Config 运行时配置，集中管理所有可调参数。
//
// 设计思路：字段名用 Go 惯例（大驼峰），环境变量名用全大写下划线，
// 两者的对应关系由 `env:"XXX"` tag 声明 —— 这样配置文件里叫什么、
// 代码里叫什么各自独立，改一边不用动另一边。
//
// 全部字段都是「可缺省」：缺失时取类型的零值。所以要特别注意，
// 零值在这里不一定有合理含义（比如端口 0 是「系统随机分配」，不是我们想要的默认值）。
type Config struct {
	// CLASH_SECRET：Clash 外部控制接口的密钥（内核配置里的 secret 字段）。
	// 留空表示内核没设 secret —— 只在该内核没配 secret 时成立；
	// 一旦内核设了而你这里空着，所有请求都会返回 401。
	ClashSecret string `env:"CLASH_SECRET"`

	// CLASH_PORT：内核的外部控制端口（external-controller 的端口号）。
	// 默认 9097，扫描设备时探测的也是这个端口，两者必须一致。
	ClashPort int `env:"CLASH_PORT" envDefault:"9097"`

	// TIMEOUT：单次普通 HTTP 请求（/version、/configs、/proxies、PUT /configs）的超时，单位毫秒。
	// 这些都是「一问一答」的接口，局域网内通常几十毫秒就回，
	// 给 200ms 足够；给太大反而会让某台卡死的设备拖慢整批刷新。
	Timeout int `env:"TIMEOUT"`

	// NET_TIMEOUT：TCP 连接探测（扫描时为每个 IP 建一次连接）的超时，单位毫秒。
	// 和 Timeout 分开的原因是它衡量的是「端口通不通」而不是「接口回没回」，
	// 局域网里给 200ms 就够判断——超过这个时间没握手成功，基本就是不在线。
	NetTimeout int `env:"NET_TIMEOUT"`

	// StreamTimeout 流式接口（/traffic、/logs）的等待时长，单位毫秒。
	// 为什么需要单独一个：/traffic 是「约 1 秒推一条」的 SSE，/logs 是「有事件才推」，
	// 用普通请求的 Timeout（200ms）去等推送必然超时。
	// 填 0 表示按代码内置默认值（流量 1500ms、日志 3000ms）。
	StreamTimeout int `env:"STREAM_TIMEOUT"`
}

// loadConfig 读取配置：先加载 .env，再从环境变量解析成 Config。
//
// 返回值：解析好的 Config；解析失败时返回零值 Config 和错误。
//
// 读取顺序（这一步决定了「谁覆盖谁」）：
//
//	① 进程环境变量（真正的 shell 环境，优先级最高，godotenv.Load 不会覆盖它）
//	② .env 文件里的键值（godotenv 会读进来，但不会覆盖已存在的环境变量）
//	③ 结构体零值（前两者都没提供时）
//
// 所以临时改参数可以用「命令行设环境变量」的方式，不用动 .env：
//
//	Windows:  set TIMEOUT=500 && app.exe
//	Linux:    TIMEOUT=500 ./app
func loadConfig() (Config, error) {
	// 将 .env 文件中的环境变量加载到当前进程，以便后续用 env 包解析。
	// godotenv 的行为：文件不存在只返回错误、不改动任何环境变量；
	// 文件存在时逐行 KEY=VALUE 写入进程环境，但「已存在的变量不覆盖」。
	if godotEnvErr := godotenv.Load(); godotEnvErr != nil {
		// 没有 .env 是很常见的情况（比如直接跑编译好的 exe），
		// 所以这里只提示一句，不当成错误向上返回。
		fmt.Println("不存在 .env 文件, 使用默认配置:", godotEnvErr)
	}

	// 用 env 包把环境变量解析进结构体：字段名靠 tag 里的 env:"XXX" 对应。
	// ParseAs 的语义是「从零值开始填」，所以类型转换失败（比如 CLASH_PORT=abc）
	// 会在这里返回错误，而不是静默给 0。
	configLocal, envErr := env.ParseAs[Config]()
	if envErr != nil {
		return Config{}, envErr
	}

	return configLocal, nil
}

// LocalConfig 是全局唯一的运行时配置，包被 import 时就完成加载。
//
// 用「包级变量 + 立即求值」而不是「显式 Init() 调用」的理由：
// 常量式的配置全项目随处要用（ClashControlMethod、getOnlineIP、ui、worker），
// 让它跟着包初始化自动就绪，调用方就不用关心「有没有初始化过」。
// 代价是：错误只能在 init 里 panic（见下），不能优雅地提示用户。
var LocalConfig, localConfigErr = loadConfig()

// init 判断配置加载是否成功。
//
// 这里选择 panic 而不是返回错误：配置解析失败意味着 env 的 tag 和值不匹配
// （比如 CLASH_PORT=abc），属于「程序一启动就该发现的错误」，
// 与其带着半份配置继续跑（后面每个请求都会莫名其妙失败），不如立刻炸掉，
// 让错误栈直接指到出问题的那一行。
func init() {
	if localConfigErr != nil {
		panic(localConfigErr)
	}
}
