package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// ================================================================
// 容器状态常量
// ================================================================
// 对应 OCI Runtime Spec 定义的容器生命周期状态

const (
	StateCreating = "creating" // 正在创建
	StateCreated  = "created"  // 已创建，等待 start
	StateRunning  = "running"  // 正在运行
	StateStopped  = "stopped"  // 已停止
)

// ================================================================
// 容器状态目录
// ================================================================
// 真实 runc 默认使用 /run/runc/<container-id>/
// 这里简化为 /tmp/my-runc/<container-id>/

const defaultStateRoot = "/tmp/my-runc"

// ================================================================
// Container 结构体
// ================================================================
// 简化版的 libcontainer.Container
// 对应 runc/libcontainer/container_linux.go 中的 Container struct

type Container struct {
	// 容器唯一 ID
	ID string `json:"id"`

	// 容器状态目录（存放 state.json, exec.fifo 等）
	// 对应 runc 中的 stateDir
	StateDir string `json:"-"`

	// 容器的 OCI 配置（从 config.json 解析）
	// 对应 runc 中的 config *configs.Config
	Config *Spec `json:"config"`

	// init 进程的 PID（在宿主机 namespace 中的 PID）
	// 对应 runc 中的 initProcess.pid()
	InitProcessPid int `json:"init_process_pid"`

	// 容器当前状态
	Status string `json:"status"`

	// 创建时间
	Created time.Time `json:"created"`

	// Bundle 路径（config.json 所在目录的绝对路径）
	Bundle string `json:"bundle"`
}

// ================================================================
// 创建容器对象
// ================================================================
// 对应 runc/libcontainer/factory_linux.go 中的 Create() 函数
//
// 真实 runc 的 Create 做了以下事情：
// 1. 验证 id 合法性
// 2. 验证 config 合法性
// 3. 创建 stateDir 目录
// 4. 初始化 cgroupManager
// 5. 检查 cgroup 不存在或为空
// 6. 返回 Container 对象（状态为 stopped）
//
// 这里简化为：验证 → 创建目录 → 返回对象

func createContainerObj(id string, spec *Spec) (*Container, error) {
	// 验证容器 ID
	if id == "" {
		return nil, fmt.Errorf("容器 ID 不能为空")
	}

	// 构建状态目录路径
	stateDir := filepath.Join(defaultStateRoot, id)

	// 检查容器是否已存在（对应 runc 中的 ErrExist 检查）
	if _, err := os.Stat(stateDir); err == nil {
		return nil, fmt.Errorf("容器 %q 已存在", id)
	}

	// 创建状态目录
	// 真实 runc: os.MkdirAll(root, 0o700) + os.Mkdir(stateDir, 0o711)
	if err := os.MkdirAll(stateDir, 0o711); err != nil {
		return nil, fmt.Errorf("创建状态目录失败: %w", err)
	}

	// 获取当前工作目录作为 bundle 路径
	bundle, _ := os.Getwd()

	c := &Container{
		ID:       id,
		StateDir: stateDir,
		Config:   spec,
		Status:   StateCreating,
		Created:  time.Now(),
		Bundle:   bundle,
	}

	return c, nil
}

// ================================================================
// 保存/加载容器状态
// ================================================================
// 对应 runc 中的 state.json 读写

// saveState 将容器状态写入 state.json
// 对应 runc/libcontainer/container_linux.go 中的 updateState()
func (c *Container) saveState() error {
	stateFile := filepath.Join(c.StateDir, "state.json")
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化状态失败: %w", err)
	}
	return os.WriteFile(stateFile, data, 0o644)
}

// loadContainer 从状态目录加载容器
// 对应 runc/libcontainer/factory_linux.go 中的 Load() 函数
func loadContainer(id string) (*Container, error) {
	stateDir := filepath.Join(defaultStateRoot, id)
	stateFile := filepath.Join(stateDir, "state.json")

	data, err := os.ReadFile(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("容器 %q 不存在", id)
		}
		return nil, fmt.Errorf("读取状态失败: %w", err)
	}

	var c Container
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("解析状态失败: %w", err)
	}
	c.StateDir = stateDir
	return &c, nil
}

// ================================================================
// 销毁容器
// ================================================================
// 对应 runc/libcontainer/container_linux.go 中的 Destroy()

func (c *Container) destroy() error {
	return os.RemoveAll(c.StateDir)
}
