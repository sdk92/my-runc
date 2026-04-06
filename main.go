package main

import (
	"fmt"
	"os"
)

const specConfig = "config.json"

func main() {
	// 简化版：不使用 urfave/cli，直接解析 os.Args
	// runc 用法: my-runc <command> [args...]
	//   my-runc create <container-id>     -- 创建容器（不启动用户进程）
	//   my-runc start  <container-id>     -- 启动已创建的容器
	//   my-runc run    <container-id>     -- create + start 一步到位
	//   my-runc state  <container-id>     -- 查看容器状态
	//   my-runc delete <container-id>     -- 删除容器
	//
	// 特殊用法（内部调用，用户不直接使用）:
	//   my-runc init                      -- 容器内初始化进程

	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}

	// ========================================================
	// 关键点：init 命令必须在 main() 之前处理！
	// ========================================================
	// 在真实 runc 中，这是通过 Go 的 init() 函数 +
	// nsexec.c 的 __attribute__((constructor)) 实现的。
	// 这里简化为在 main 最早期处理。
	//
	// 为什么？因为当 runc 通过 /proc/self/exe init 重新执行自己时，
	// 新进程已经在新的 namespace 中了，需要立刻进行容器内初始化，
	// 而不是走正常的 CLI 流程。

	switch os.Args[1] {
	case "init":
		// 容器内的初始化进程（子进程侧）
		if err := initContainer(); err != nil {
			fmt.Fprintf(os.Stderr, "init error: %v\n", err)
			os.Exit(1)
		}
		// initContainer 正常情况下不会返回（会 execve 用户程序）
		os.Exit(0)

	case "create":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: my-runc create <container-id>\n")
			os.Exit(1)
		}
		if err := createCommand(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "create error: %v\n", err)
			os.Exit(1)
		}

	case "start":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: my-runc start <container-id>\n")
			os.Exit(1)
		}
		if err := startCommand(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "start error: %v\n", err)
			os.Exit(1)
		}

	case "run":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: my-runc run <container-id>\n")
			os.Exit(1)
		}
		if err := runCommand(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "run error: %v\n", err)
			os.Exit(1)
		}

	case "state":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: my-runc state <container-id>\n")
			os.Exit(1)
		}
		if err := stateCommand(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "state error: %v\n", err)
			os.Exit(1)
		}

	case "delete":
		if len(os.Args) < 3 {
			fmt.Fprintf(os.Stderr, "Usage: my-runc delete <container-id>\n")
			os.Exit(1)
		}
		if err := deleteCommand(os.Args[2]); err != nil {
			fmt.Fprintf(os.Stderr, "delete error: %v\n", err)
			os.Exit(1)
		}

	default:
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `my-runc - 简化版 OCI 容器运行时

用法: my-runc <command> <container-id>

命令:
  create  <id>   创建容器（不启动用户进程，等待 start）
  start   <id>   启动已创建的容器
  run     <id>   创建并立即启动容器（= create + start）
  state   <id>   查看容器状态
  delete  <id>   删除已停止的容器

说明:
  需要在包含 config.json 和 rootfs/ 的 bundle 目录下执行。
  使用 --bundle 或 -b 指定 bundle 路径（暂未实现，默认当前目录）。
`)
}
