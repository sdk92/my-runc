package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// ================================================================
// runc create 命令
// ================================================================
// 对应 runc/create.go → startContainer(context, CT_ACT_CREATE, nil)
//
// 真实 runc 的 create 流程：
// 1. setupSpec()        → 加载 config.json
// 2. createContainer()  → 创建 Container 对象 + stateDir
// 3. runner.run()       → 启动 init 进程，但 init 进程阻塞在 exec.fifo
// 4. create 退出，容器处于 "created" 状态
//
// 简化版：
// 1. 加载 config.json
// 2. 创建 Container 对象
// 3. fork 子进程进入新 namespace
// 4. 子进程阻塞在 exec.fifo 等待 start
// 5. 父进程记录状态后退出

func createCommand(containerID string) error {
	fmt.Printf("[create] 开始创建容器 %q\n", containerID)

	// ---- 第1步：加载 config.json ----
	// 对应 runc/utils.go: setupSpec()
	// 真实 runc 还支持 --bundle 参数指定路径
	spec, err := loadSpec(specConfig)
	if err != nil {
		return err
	}
	fmt.Printf("[create] 已加载 config.json, 命令: %v\n", spec.Process.Args)

	// ---- 第2步：创建容器对象 ----
	// 对应 runc/utils_linux.go: createContainer()
	//   → specconv.CreateLibcontainerConfig()  // Spec → 内部 Config
	//   → libcontainer.Create()                // 创建目录 + Container 对象
	container, err := createContainerObj(containerID, spec)
	if err != nil {
		return err
	}
	fmt.Printf("[create] 状态目录: %s\n", container.StateDir)

	// ---- 第3步：创建 exec.fifo ----
	// 对应 runc/libcontainer/container_linux.go: createExecFifo()
	//
	// exec.fifo 是 create/start 两步模式的核心同步机制：
	// - create 时：init 进程做完所有初始化后，向 fifo 写入 "0"，此写入会阻塞
	//              直到有人从另一端读取（即 start 命令）
	// - start 时：从 fifo 读取数据，init 进程的写入返回，随后执行 execve
	fifoPath := filepath.Join(container.StateDir, "exec.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o622); err != nil {
		container.destroy()
		return fmt.Errorf("创建 exec.fifo 失败: %w", err)
	}
	fmt.Printf("[create] 已创建 exec.fifo: %s\n", fifoPath)

	// ---- 第4步：启动 init 进程 ----
	// 对应 runc/libcontainer/container_linux.go: start()
	//   → newParentProcess()  // 构建要 fork 的命令
	//   → parent.start()      // 执行 fork+exec
	//
	// 真实 runc 中这里非常复杂：
	// 1. 构建 /proc/self/exe init 命令
	// 2. 设置 Cloneflags（CLONE_NEWNS | CLONE_NEWPID | ...）
	// 3. 通过 socketpair 传递 bootstrap data
	// 4. nsexec.c 在 Go runtime 之前执行三阶段 fork
	//
	// 简化版：直接用 Go 的 os/exec + SysProcAttr.Cloneflags
	pid, err := startInitProcess(container)
	if err != nil {
		container.destroy()
		return fmt.Errorf("启动 init 进程失败: %w", err)
	}

	// ---- 第5步：保存状态 ----
	// 对应 runc/libcontainer/container_linux.go: updateState()
	container.InitProcessPid = pid
	container.Status = StateCreated
	if err := container.saveState(); err != nil {
		container.destroy()
		return fmt.Errorf("保存状态失败: %w", err)
	}

	fmt.Printf("[create] 容器 %q 创建成功, init PID=%d, 状态=%s\n",
		containerID, pid, container.Status)
	fmt.Printf("[create] init 进程正在 exec.fifo 上阻塞，等待 start 命令...\n")
	return nil
}

// ================================================================
// runc start 命令
// ================================================================
// 对应 runc/start.go → container.Exec()
//
// 真实 runc 的 start 流程：
// 1. Load() 加载已有容器
// 2. container.Exec()
//    → 打开 exec.fifo 读取端（阻塞打开，直到 init 进程写入）
//    → 读取到数据后，删除 fifo 文件
//    → init 进程的 fifo.Write 返回，随后执行 execve
//
// 简化版：打开 fifo 读取，触发 init 进程继续执行

func startCommand(containerID string) error {
	fmt.Printf("[start] 启动容器 %q\n", containerID)

	// 加载容器状态
	container, err := loadContainer(containerID)
	if err != nil {
		return err
	}

	if container.Status != StateCreated {
		return fmt.Errorf("容器状态为 %q，只有 %q 状态的容器可以 start",
			container.Status, StateCreated)
	}

	// 打开 exec.fifo 并读取
	// 对应 runc/libcontainer/container_linux.go: exec()
	//   → awaitFifoOpen() → fifoOpen(path, true) // 阻塞打开
	//   → readFromExecFifo()                      // 读取数据
	fifoPath := filepath.Join(container.StateDir, "exec.fifo")
	fmt.Printf("[start] 打开 exec.fifo，触发 init 进程执行 execve...\n")

	f, err := os.OpenFile(fifoPath, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("打开 exec.fifo 失败: %w", err)
	}

	buf := make([]byte, 1)
	_, err = f.Read(buf)
	f.Close()
	if err != nil {
		return fmt.Errorf("读取 exec.fifo 失败: %w", err)
	}

	// 删除 fifo 文件
	os.Remove(fifoPath)

	// 更新状态
	container.Status = StateRunning
	container.saveState()

	fmt.Printf("[start] 容器 %q 已启动\n", containerID)
	return nil
}

// ================================================================
// runc run 命令
// ================================================================
// 对应 runc/run.go → startContainer(context, CT_ACT_RUN, nil)
//
// 真实 runc 中 run = create + start 的原子操作：
// container.Run(process)
//   → c.start(process)  // 同 create
//   → c.exec()          // 同 start，立刻打开 fifo
//
// 简化版：create + start 串行执行

func runCommand(containerID string) error {
	fmt.Printf("[run] 创建并运行容器 %q\n", containerID)

	// 加载配置
	spec, err := loadSpec(specConfig)
	if err != nil {
		return err
	}

	// 创建容器对象
	container, err := createContainerObj(containerID, spec)
	if err != nil {
		return err
	}

	// 创建 exec.fifo
	fifoPath := filepath.Join(container.StateDir, "exec.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o622); err != nil {
		container.destroy()
		return fmt.Errorf("创建 exec.fifo 失败: %w", err)
	}

	// 启动 init 进程
	pid, err := startInitProcess(container)
	if err != nil {
		container.destroy()
		return fmt.Errorf("启动 init 进程失败: %w", err)
	}

	container.InitProcessPid = pid
	container.Status = StateCreated
	container.saveState()

	// run 模式下，立刻触发 start（打开 fifo）
	// 对应 container.Run() 中调用 c.exec()
	fmt.Printf("[run] 触发 exec.fifo，启动用户进程...\n")
	f, err := os.OpenFile(fifoPath, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("打开 exec.fifo 失败: %w", err)
	}
	buf := make([]byte, 1)
	f.Read(buf)
	f.Close()
	os.Remove(fifoPath)

	container.Status = StateRunning
	container.saveState()

	// 等待容器进程退出
	// 真实 runc 在前台模式下通过 signalHandler.forward() 等待
	fmt.Printf("[run] 容器 %q 正在运行, PID=%d\n", containerID, pid)
	fmt.Printf("[run] 等待容器进程退出...\n")

	var ws syscall.WaitStatus
	_, err = syscall.Wait4(pid, &ws, 0, nil)
	if err != nil {
		// 进程可能已经退出
		fmt.Printf("[run] Wait4 error: %v (进程可能已退出)\n", err)
	} else {
		fmt.Printf("[run] 容器进程退出, exit code=%d\n", ws.ExitStatus())
	}

	// 清理
	container.Status = StateStopped
	container.saveState()
	return nil
}

// ================================================================
// runc state 命令
// ================================================================
// 对应 runc/state.go → container.State()

func stateCommand(containerID string) error {
	container, err := loadContainer(containerID)
	if err != nil {
		return err
	}

	// 以 OCI 格式输出状态
	state := map[string]interface{}{
		"ociVersion": "1.0.2",
		"id":         container.ID,
		"status":     container.Status,
		"pid":        container.InitProcessPid,
		"bundle":     container.Bundle,
		"created":    container.Created.Format("2006-01-02T15:04:05Z"),
	}

	data, _ := json.MarshalIndent(state, "", "  ")
	fmt.Println(string(data))
	return nil
}

// ================================================================
// runc delete 命令
// ================================================================
// 对应 runc/delete.go → container.Destroy()

func deleteCommand(containerID string) error {
	container, err := loadContainer(containerID)
	if err != nil {
		return err
	}

	if container.Status == StateRunning {
		return fmt.Errorf("无法删除正在运行的容器，请先停止")
	}

	if err := container.destroy(); err != nil {
		return fmt.Errorf("删除容器失败: %w", err)
	}

	fmt.Printf("[delete] 容器 %q 已删除\n", containerID)
	return nil
}
