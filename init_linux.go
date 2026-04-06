package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// ================================================================
// 容器内初始化进程（子进程侧）
// ================================================================
// 对应 runc/init.go → libcontainer.Init()
//   → runc/libcontainer/init_linux.go: Init()
//     → runc/libcontainer/standard_init_linux.go: linuxStandardInit.Init()
//
// 真实 runc 的 init 进程执行顺序：
//
// [阶段1: C 代码，Go runtime 之前]  ← nsexec.c constructor
//   nsexec()
//     → 读取 bootstrap data（通过 initPipe）
//     → runc:[0:PARENT] clone → runc:[1:CHILD]
//     → setns() 加入 namespace / unshare() 创建 namespace
//     → runc:[1:CHILD] clone → runc:[2:INIT]（进入新 PID ns）
//     → 返回，Go runtime 接管
//
// [阶段2: Go 代码，Go runtime 之后]  ← init.go 的 init() 函数
//   libcontainer.Init()
//     → 从 initPipe 读取 initConfig（JSON）
//     → linuxStandardInit.Init():
//       1. setupNetwork()          // 配置 loopback 等
//       2. prepareRootfs()         // 设置挂载点
//          → pivotRoot()           // 切换根文件系统
//       3. setupConsole()          // 配置 TTY（如果需要）
//       4. sethostname()           // 设置主机名
//       5. 应用 apparmor/selinux
//       6. 设置 sysctl
//       7. readonlyPaths/maskPaths
//       8. seccomp 过滤器
//       9. finalizeNamespace()     // drop capabilities, setuid/setgid
//      10. syncParentReady()       // 通知父进程"我准备好了"
//      11. fifo.Write("0")         // 写入 exec.fifo（阻塞，等待 start）
//      12. execve(用户程序)        // 替换进程映像
//
// 简化版：
// - 跳过阶段1（不用 nsexec.c，Go 的 Cloneflags 已完成 namespace 创建）
// - 阶段2 只保留核心步骤：挂载 → pivot_root → hostname → exec.fifo → execve

func initContainer() error {
	fmt.Printf("[init] init 进程启动, PID=%d\n", os.Getpid())

	// ---- 读取配置 ----
	// 真实 runc: 从 initPipe(socketpair) 读取 JSON 格式的 initConfig
	// 简化版: 从环境变量获取路径，然后读取 config.json
	stateDir := os.Getenv("_MY_RUNC_STATEDIR")
	bundle := os.Getenv("_MY_RUNC_BUNDLE")
	containerID := os.Getenv("_MY_RUNC_ID")

	if stateDir == "" || bundle == "" {
		return fmt.Errorf("缺少环境变量 _MY_RUNC_STATEDIR 或 _MY_RUNC_BUNDLE")
	}

	fmt.Printf("[init] 容器 ID=%s, bundle=%s\n", containerID, bundle)

	// 加载 config.json
	configPath := filepath.Join(bundle, specConfig)
	spec, err := loadSpec(configPath)
	if err != nil {
		return fmt.Errorf("加载配置失败: %w", err)
	}

	// ---- 准备 rootfs ----
	// 对应 runc/libcontainer/standard_init_linux.go:
	//   prepareRootfs(l.pipe, l.config)
	//   finalizeRootfs(l.config.Config)
	rootfs := filepath.Join(bundle, spec.Root.Path)
	fmt.Printf("[init] rootfs 路径: %s\n", rootfs)

	if err := setupRootfs(rootfs, spec); err != nil {
		return fmt.Errorf("设置 rootfs 失败: %w", err)
	}

	// ---- 设置 hostname ----
	// 对应 runc/libcontainer/standard_init_linux.go:
	//   if hostname := l.config.Config.Hostname; hostname != "" {
	//       unix.Sethostname([]byte(hostname))
	//   }
	if spec.Hostname != "" {
		fmt.Printf("[init] 设置 hostname: %s\n", spec.Hostname)
		if err := syscall.Sethostname([]byte(spec.Hostname)); err != nil {
			// UTS namespace 未创建时会失败，不致命
			fmt.Printf("[init] 设置 hostname 失败（可能未创建 UTS namespace）: %v\n", err)
		}
	}

	// ---- 等待 exec.fifo（create/start 同步点）----
	// 对应 runc/libcontainer/standard_init_linux.go 的最后阶段:
	//
	//   // 关闭与父进程的通信 pipe
	//   l.pipe.Close()
	//   l.logPipe.Close()
	//
	//   // 打开 fifo 写入端（O_WRONLY），会阻塞直到有人打开读取端
	//   fifoFile, _ := pathrs.Reopen(l.fifoFile, unix.O_WRONLY|unix.O_CLOEXEC)
	//   fifoFile.Write([]byte("0"))
	//
	// 当 "runc start" 打开 fifo 读取端时，Write 返回，
	// init 进程继续执行 execve。
	//
	// 为什么用 FIFO 而不是 pipe/signal？
	// 因为 FIFO 是文件系统对象，runc create 退出后仍然存在。
	// runc start 可以在任意时刻打开它来触发容器启动。

	fifoPath := filepath.Join(stateDir, "exec.fifo")
	fmt.Printf("[init] 等待 exec.fifo 信号（阻塞中，等待 start 命令）...\n")

	// O_WRONLY 打开 FIFO 会阻塞，直到另一端以 O_RDONLY 打开
	fifo, err := os.OpenFile(fifoPath, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("打开 exec.fifo 失败: %w", err)
	}
	// 写入 "0" 表示准备就绪
	fifo.Write([]byte("0"))
	fifo.Close()

	fmt.Printf("[init] exec.fifo 信号已收到，准备执行用户程序\n")

	// ---- execve 用户程序 ----
	// 对应 runc/libcontainer/standard_init_linux.go:
	//   return linux.Exec(name, l.config.Args, l.config.Env)
	//
	// 这是 init 进程的最后一步：
	// syscall.Exec() 会用新程序替换当前进程映像。
	// 调用成功后，当前 Go 程序不再存在，进程变成用户指定的程序。
	// 容器内的 PID 1 就变成了用户程序。
	return execUserProcess(spec)
}

// ================================================================
// 设置 rootfs
// ================================================================
// 对应 runc/libcontainer/rootfs_linux.go:
//   prepareRootfs() + finalizeRootfs()
//
// 真实 runc 的 rootfs 设置极其复杂，包括：
// 1. 处理所有 mount 配置（bind mount, tmpfs, proc, sysfs, devpts...）
// 2. 创建设备节点（/dev/null, /dev/zero, /dev/random...）
// 3. 创建 /dev/symlinks（stdin, stdout, stderr, fd, ptmx）
// 4. pivot_root 切换根文件系统
// 5. chdir("/")
// 6. 如果 readonly，remount rootfs 为只读
//
// 简化版只做：挂载 /proc → pivot_root → 基础挂载

func setupRootfs(rootfs string, spec *Spec) error {
	fmt.Printf("[init/rootfs] 开始设置 rootfs\n")

	// ---- 挂载传播设置 ----
	// 真实 runc: mount("", "/", "", MS_SLAVE|MS_REC, "")
	// 确保容器内的挂载事件不会传播到宿主机
	if err := syscall.Mount("", "/", "", syscall.MS_SLAVE|syscall.MS_REC, ""); err != nil {
		fmt.Printf("[init/rootfs] 设置挂载传播失败（非致命）: %v\n", err)
	}

	// ---- 挂载 config.json 中定义的挂载点 ----
	// 对应 runc/libcontainer/rootfs_linux.go: mountToRootfs()
	// 真实 runc 对每种 mount type 有不同处理逻辑
	for _, m := range spec.Mounts {
		target := filepath.Join(rootfs, m.Destination)
		fmt.Printf("[init/rootfs] 挂载: %s (%s) → %s\n", m.Source, m.Type, target)

		// 确保目标目录存在
		os.MkdirAll(target, 0o755)

		var flags uintptr
		for _, opt := range m.Options {
			switch opt {
			case "nosuid":
				flags |= syscall.MS_NOSUID
			case "nodev":
				flags |= syscall.MS_NODEV
			case "noexec":
				flags |= syscall.MS_NOEXEC
			case "ro", "readonly":
				flags |= syscall.MS_RDONLY
			case "rbind":
				flags |= syscall.MS_BIND | syscall.MS_REC
			case "bind":
				flags |= syscall.MS_BIND
			}
		}

		if err := syscall.Mount(m.Source, target, m.Type, flags, ""); err != nil {
			fmt.Printf("[init/rootfs] 挂载 %s 失败: %v\n", m.Destination, err)
			// proc/sysfs 挂载失败在某些环境下是正常的，继续
		}
	}

	// ---- pivot_root ----
	// 对应 runc/libcontainer/rootfs_linux.go: pivotRoot()
	//
	// pivot_root 的作用：将 rootfs 设为新的根目录，
	// 并将旧的根目录挂载到一个临时位置，然后卸载它。
	//
	// 与 chroot 的区别：
	// - chroot 只改变进程的根目录引用，/proc/self/root 仍指向真实根
	// - pivot_root 真正改变了 mount namespace 的根，更安全
	//
	// 真实 runc 使用 pivot_root，但也支持 --no-pivot 回退到 chroot
	fmt.Printf("[init/rootfs] 执行 pivot_root\n")
	if err := pivotRoot(rootfs); err != nil {
		return fmt.Errorf("pivot_root 失败: %w", err)
	}

	// ---- 设置 rootfs 为只读（如果配置了）----
	if spec.Root.Readonly {
		fmt.Printf("[init/rootfs] 将 rootfs 设为只读\n")
		syscall.Mount("", "/", "", syscall.MS_REMOUNT|syscall.MS_RDONLY|syscall.MS_BIND, "")
	}

	fmt.Printf("[init/rootfs] rootfs 设置完成\n")
	return nil
}

// ================================================================
// pivot_root 实现
// ================================================================
// 对应 runc/libcontainer/rootfs_linux.go: pivotRoot()
//
// pivot_root(new_root, put_old) 的语义：
// - new_root 成为新的根目录
// - 旧根目录被移动到 put_old
//
// 典型流程：
// 1. 在 new_root 下创建临时目录 .pivot_root
// 2. pivot_root(new_root, new_root/.pivot_root)
// 3. chdir("/")
// 4. umount(.pivot_root)  ← 卸载旧根
// 5. rmdir(.pivot_root)

func pivotRoot(newRoot string) error {
	// 为了让 pivot_root 工作，new_root 必须是一个挂载点
	// 对应真实 runc: mount(rootfs, rootfs, "", MS_BIND|MS_REC, "")
	if err := syscall.Mount(newRoot, newRoot, "", syscall.MS_BIND|syscall.MS_REC, ""); err != nil {
		return fmt.Errorf("bind mount rootfs: %w", err)
	}

	// 创建临时目录存放旧根
	putOld := filepath.Join(newRoot, ".pivot_root")
	if err := os.MkdirAll(putOld, 0o700); err != nil {
		return fmt.Errorf("创建 .pivot_root 目录: %w", err)
	}

	// 执行 pivot_root
	// 对应 runc: unix.PivotRoot(rootfs, pivotDir)
	if err := syscall.PivotRoot(newRoot, putOld); err != nil {
		return fmt.Errorf("pivot_root(%s, %s): %w", newRoot, putOld, err)
	}

	// 切换到新根目录
	if err := syscall.Chdir("/"); err != nil {
		return fmt.Errorf("chdir(/): %w", err)
	}

	// 卸载旧根
	// MNT_DETACH: 延迟卸载，即使有文件还在使用
	putOld = "/.pivot_root"
	if err := syscall.Unmount(putOld, syscall.MNT_DETACH); err != nil {
		return fmt.Errorf("umount 旧根: %w", err)
	}

	// 删除临时目录
	return os.Remove(putOld)
}

// ================================================================
// 执行用户程序
// ================================================================
// 对应 runc/libcontainer/standard_init_linux.go 最后一行:
//   return linux.Exec(name, l.config.Args, l.config.Env)
//
// 内部调用 unix.Exec() → syscall execve()
// execve 会用新程序完全替换当前进程：
// - 进程 PID 不变
// - 所有 Go runtime、goroutine 等全部消失
// - 从新程序的 main() 开始执行
//
// 如果 execve 成功，这个函数永远不会返回。
// 如果返回了，说明执行失败。

func execUserProcess(spec *Spec) error {
	args := spec.Process.Args

	// 查找可执行文件的完整路径
	// 对应 runc: name, err := exec.LookPath(l.config.Args[0])
	name, err := exec.LookPath(args[0])
	if err != nil {
		return fmt.Errorf("找不到可执行文件 %q: %w", args[0], err)
	}

	// 设置环境变量
	env := spec.Process.Env
	if len(env) == 0 {
		env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	}

	// 设置工作目录
	if spec.Process.Cwd != "" {
		if err := syscall.Chdir(spec.Process.Cwd); err != nil {
			fmt.Printf("[init] 切换工作目录到 %s 失败: %v\n", spec.Process.Cwd, err)
		}
	}

	fmt.Printf("[init] execve: %s %v\n", name, args)

	// syscall.Exec = execve: 用新程序替换当前进程
	// 注意：这不是 fork+exec，是直接替换！
	// 成功后这个函数不会返回。
	return syscall.Exec(name, args, env)
}


