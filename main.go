// 程序入口。
//
// # 为什么这么短却这么讲究顺序
//
// Gio 有一条硬性要求：app.Main() 必须跑在「主 goroutine」上。
//
//	主 goroutine  ── app.Main() ── 接管系统消息循环（Windows 是 GetMessage/DispatchMessage，
//	                               Linux 是 Wayland/X11 的事件循环，macOS 是 NSApplication.run）
//	                                 这个循环和 Go 运行时的 goroutine 调度有绑定关系，
//	                                 挪到别的 goroutine 上会直接 panic，不是「不推荐」而是「不行」。
//
//	子 goroutine  ── runGUI()  ── 建窗口、收 FrameEvent、算布局、提交帧。
//	                              所有我们自己的逻辑都跑在这里（见 ui.go 的 runGUI）。
//
// 所以启动顺序是：先 go runGUI() 把窗口逻辑甩出去，再 app.Main() 占住主 goroutine。
// 顺序反过来（先 app.Main()）就永远走不到 go 那一行了 —— app.Main() 不返回。
package main

import (
	"fmt" // 出错时往 stderr 打一行，方便在终端里跑的时候能看到原因
	"os"  // os.Stderr（错误输出流）、os.Exit（立刻结束进程，带退出码）

	"gioui.org/app" // app.Main()：启动平台窗口系统的事件循环（必须占主 goroutine）
)

func main() {
	// Gio 要求 app.Main() 在主 goroutine，窗口逻辑必须放子 goroutine。
	//
	// 用匿名函数包一层的原因：runGUI() 返回 error，而 go 语句后面不能直接接
	// if 判断。包一层之后既能拿返回值，又能在这里决定「打日志 + 正常退出」。
	go func() {
		if err := runGUI(); err != nil {
			// 走到这里说明窗口异常退出（不是用户点叉）。
			// 用 Fprintln 而不是 fmt.Printf：输出到 stderr，和正常的日志流分开，
			// 用 `./app > out.txt` 重定向时错误仍然能看到终端上。
			//
			// 前面那个 `_, _ =` 是为了显式忽略 Fprintln 的两个返回值（写入字节数、错误），
			// 直接写 fmt.Fprintln(...) 也能编译，但 `go vet` 会提示「未处理错误」。
			_, _ = fmt.Fprintln(os.Stderr, "GUI 退出:", err)
		}
		// 显式 os.Exit(0)：runGUI 返回后这个 goroutine 就结束了，
		// 但主 goroutine 还在 app.Main() 里转（它是事件循环，不会自己退出），
		// 不主动退出的话进程会挂在那里，窗口已经没了却还在跑。
		os.Exit(0)
	}()

	// 把主 goroutine 交给平台的窗口系统。这一行不返回，直到进程被 os.Exit 结束。
	app.Main()
}
