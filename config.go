package main

import (
	"encoding/json"
	"fmt"
	"os"
)

// ================================================================
// 简化版 OCI config.json 结构
// ================================================================
// 真实 runc 使用 opencontainers/runtime-spec/specs-go 包定义的完整 Spec。
// 这里只保留 create 流程需要的核心字段。

// Spec 对应 config.json 的顶层结构
type Spec struct {
	Version string   `json:"ociVersion"`
	Process *Process `json:"process"`
	Root    *Root    `json:"root"`
	Mounts  []Mount  `json:"mounts"`
	Linux   *Linux   `json:"linux,omitempty"`

	// 真实 runc 还有: Hooks, Annotations, Hostname 等
	Hostname string `json:"hostname,omitempty"`
}

// Process 定义容器内要运行的进程
type Process struct {
	Terminal bool     `json:"terminal"`
	Args     []string `json:"args"`
	Env      []string `json:"env"`
	Cwd      string   `json:"cwd"`

	// 真实 runc 还有: User, Capabilities, Rlimits, NoNewPrivileges,
	// ApparmorProfile, SelinuxLabel, Scheduler 等
}

// Root 定义容器的根文件系统
type Root struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly,omitempty"`
}

// Mount 定义一个挂载点
type Mount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
}

// Linux 包含 Linux 特有的配置
type Linux struct {
	Namespaces []Namespace `json:"namespaces,omitempty"`

	// 真实 runc 还有: Resources(cgroup), Seccomp, Devices,
	// UIDMappings, GIDMappings, MaskedPaths, ReadonlyPaths 等
}

// Namespace 定义一个要创建/加入的 namespace
type Namespace struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"` // 空 = 创建新的, 非空 = 加入已有的
}

// ================================================================
// 加载 config.json
// ================================================================

// loadSpec 从指定路径加载 OCI 配置
// 对应 runc 中的 spec.go:loadSpec()
func loadSpec(path string) (*Spec, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("配置文件 %s 不存在，请确保在 OCI bundle 目录下执行", path)
		}
		return nil, err
	}
	defer f.Close()

	var spec Spec
	if err := json.NewDecoder(f).Decode(&spec); err != nil {
		return nil, fmt.Errorf("解析 config.json 失败: %w", err)
	}

	// 基本验证
	if spec.Process == nil {
		return nil, fmt.Errorf("config.json 中缺少 process 配置")
	}
	if len(spec.Process.Args) == 0 {
		return nil, fmt.Errorf("config.json 中 process.args 不能为空")
	}
	if spec.Root == nil {
		return nil, fmt.Errorf("config.json 中缺少 root 配置")
	}

	return &spec, nil
}
