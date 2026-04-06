package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

// ================================================================
// 启动 init 进程（父进程侧）
// ================================================================
// 对应 runc/libcontainer/container_linux.go: start()
//   → newParentProcess()
//     → newInitProcess()
//   → parent.start()
//
// 真实 runc 的流程（极度复杂）：
// 1. 构建 cmd: /proc/self/exe init
// 2. 设置 SysProcAttr.Cloneflags 为需要的 namespace flags
// 3. 创建 socketpair 用于父子进程通信
// 4. cmd.Start() → fork+exec
// 5. 子进程中 nsexec.c 先于 Go runtime 执行：
//    - runc:[0:PARENT] 读取 bootstrap data
//    - clone() → runc:[1:CHILD] setns/unshare namespace
//    - clone() → runc:[2:INIT] 进入新 PID namespace
// 6. Go runtime 在 runc:[2:INIT] 中启动
// 7. 父进程通过 socketpair 发送配置、同步状态
//
// 简化版：
// - 不用 nsexec.c，直接利用 Go 的 Cloneflags
// - 不用三阶段 fork，一次 fork 完成
// - 通过环境变量传递配置（替代 socketpair + netlink 消息）
// - 限制：无法在 Go runtime 之前设置 namespace，
//   所以 user namespace 等高级功能不完美

func startInitProcess(container *Container) (int, error) {
	// ---- 构建 init 命令 ----
	// 对应 runc/libcontainer/container_linux.go: newParentProcess()
	//
	// 真实 runc: cmd = exec.Command("/proc/self/exe", "init")
	// /proc/self/exe 指向当前进程的可执行文件，这样子进程执行的
	// 还是 runc 自身，但参数为 "init"，会走 init 分支
	cmd := exec.Command("/proc/self/exe", "init")

	// ---- 设置 namespace flags ----
	// 对应 runc/libcontainer/configs/namespaces_syscall.go: CloneFlags()
	//
	// 真实 runc 从 config.json 的 linux.namespaces 解析 clone flags，
	// 然后设置到 SysProcAttr.Cloneflags 中。
	// 注意：真实 runc 中这些 flags 是传给 nsexec.c 的，
	// nsexec.c 用 clone() 系统调用创建子进程。
	// 简化版直接用 Go 的 SysProcAttr。
	cloneFlags := buildCloneFlags(container.Config)

	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: cloneFlags,

		// 真实 runc 中还设置了:
		// - Pdeathsig:   unix.SIGKILL  // 父进程死亡时杀死子进程
		// - AmbientCaps: ...           // ambient capabilities
		// 简化版暂不设置
	}

	// ---- 传递配置信息给子进程 ----
	// 真实 runc 通过 socketpair 发送 netlink 格式的 bootstrap data，
	// 以及通过 initPipe 发送 JSON 格式的 initConfig。
	//
	// 简化版通过环境变量传递关键信息。
	cmd.Env = append(os.Environ(),
		// 告诉 init 进程状态目录在哪
		"_MY_RUNC_STATEDIR="+container.StateDir,
		// 告诉 init 进程 bundle 目录（rootfs 的相对路径基于此）
		"_MY_RUNC_BUNDLE="+container.Bundle,
		// 告诉 init 进程容器 ID
		"_MY_RUNC_ID="+container.ID,
	)

	// ---- 设置 stdio ----
	// 对应 runc/utils_linux.go: setupIO()
	// 真实 runc 支持 TTY 模式（通过 console socket 传递 pty）
	// 和 pipe 模式。
	// 简化版：直接继承父进程的 stdio。
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	// ---- 启动子进程 ----
	// 对应 runc/libcontainer/process_linux.go: (p *initProcess) start()
	//
	// 真实 runc 的 start() 做了很多事：
	// 1. cmd.Start()                    // fork+exec
	// 2. 发送 bootstrapData            // clone flags, ns paths, uid/gid maps
	// 3. 等待 nsexec.c 完成            // 三阶段 fork
	// 4. 将 init 进程放入 cgroup       // cgroupManager.Apply(pid)
	// 5. 发送 initConfig               // JSON 格式的完整配置
	// 6. 等待 init 进程完成初始化       // syncParentReady
	// 7. 处理 seccomp fd               // syncParentSeccomp
	// 8. 更新容器状态
	//
	// 简化版：直接 Start() 然后返回 PID
	fmt.Printf("[process] 执行: /proc/self/exe init\n")
	fmt.Printf("[process] Clone flags: 0x%x\n", cloneFlags)

	if err := cmd.Start(); err != nil {
		return -1, fmt.Errorf("fork+exec 失败: %w", err)
	}

	pid := cmd.Process.Pid
	fmt.Printf("[process] init 进程已启动, PID=%d\n", pid)

	// 真实 runc 在这里会：
	// 1. 等待子进程完成 namespace 设置
	// 2. 将子进程加入 cgroup
	// 3. 发送完整配置
	// 4. 等待子进程报告 "ready"
	// 简化版跳过这些同步步骤

	// 释放 cmd.Process，让子进程独立运行
	// （不等待子进程退出，因为 create 模式下父进程先退出）
	cmd.Process.Release()

	return pid, nil
}

// ================================================================
// 构建 clone flags
// ================================================================
// 对应 runc/libcontainer/configs/namespaces_syscall.go: CloneFlags()
//
// 将 config.json 中的 namespace 类型映射为 Linux clone flags。
// 只有 path 为空的 namespace 才需要 clone flag（创建新的）。
// 如果 path 非空，表示加入已有的 namespace（通过 setns，不需要 clone flag）。

func buildCloneFlags(spec *Spec) uintptr {
	var flags uintptr

	if spec.Linux == nil {
		return flags
	}

	// namespace 类型 → clone flag 映射表
	// 对应 runc/libcontainer/configs/namespaces_syscall.go 中的 CloneFlags
	nsMap := map[string]uintptr{
		"pid":     syscall.CLONE_NEWPID,
		"network": syscall.CLONE_NEWNET,
		"mount":   syscall.CLONE_NEWNS,
		"uts":     syscall.CLONE_NEWUTS,
		"ipc":     syscall.CLONE_NEWIPC,
		"user":    syscall.CLONE_NEWUSER,
		// cgroup namespace: syscall.CLONE_NEWCGROUP (0x02000000)
		// Go 标准库可能没有这个常量，真实 runc 用 golang.org/x/sys/unix
		"cgroup": 0x02000000,
	}

	for _, ns := range spec.Linux.Namespaces {
		// 只有 path 为空时才创建新 namespace
		// path 非空表示加入已有的（通过 setns，在 init 进程中处理）
		if ns.Path == "" {
			if flag, ok := nsMap[ns.Type]; ok {
				flags |= flag
				fmt.Printf("[process] 创建新 namespace: %s (flag=0x%x)\n", ns.Type, flag)
			}
		} else {
			fmt.Printf("[process] 加入已有 namespace: %s (path=%s)\n", ns.Type, ns.Path)
		}
	}

	return flags
}
