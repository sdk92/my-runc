# my-runc：简化版 OCI 容器运行时

这是一个学习用的简化版 runc 实现，保留了 `runc create` 的核心流程骨架，
去掉了 nsexec.c 三阶段 fork、seccomp、AppArmor、cgroup 等复杂特性。

## 与真实 runc 的对应关系

```
my-runc 文件               →  runc 对应文件
─────────────────────────────────────────────────────────
main.go                    →  main.go + init.go
config.go                  →  spec.go + libcontainer/configs/
container.go               →  libcontainer/container_linux.go
                              + libcontainer/factory_linux.go
                              + libcontainer/state_linux.go
commands.go                →  create.go + start.go + run.go
                              + delete.go + state.go
                              + utils_linux.go (startContainer, runner)
process_linux.go           →  libcontainer/process_linux.go
                              + libcontainer/container_linux.go (newParentProcess)
init_linux.go              →  libcontainer/standard_init_linux.go
                              + libcontainer/rootfs_linux.go
                              + libcontainer/nsenter/nsexec.c (简化掉了)
```

## 简化了什么？

| 特性 | 真实 runc | my-runc |
|------|-----------|---------|
| Namespace 创建 | nsexec.c 三阶段 fork (C constructor) | Go SysProcAttr.Cloneflags |
| 父子进程通信 | socketpair + netlink 消息格式 | 环境变量 |
| 配置传递 | initPipe (JSON over unix socket) | 直接读取 config.json 文件 |
| Cgroup 管理 | cgroupfs v1/v2 + systemd 驱动 | 未实现 |
| Seccomp | BPF 过滤器 | 未实现 |
| Capabilities | 5 种集合精细控制 | 未实现 |
| AppArmor/SELinux | 支持 | 未实现 |
| User Namespace | 完整支持 + uid/gid mapping | 未实现 |
| TTY | console socket + pty | 继承 stdio |
| CRIU | checkpoint/restore | 未实现 |
| 安全审计 | CVE 防护、fd 泄露检查 | 未实现 |

## 编译

```bash
cd my-runc
go build -o my-runc .
```

## 测试

### 准备 rootfs（使用 Docker 导出）

```bash
# 创建测试 bundle 目录
mkdir -p /tmp/test-bundle/rootfs

# 使用 Docker 导出 busybox 作为 rootfs
docker export $(docker create busybox) | tar -C /tmp/test-bundle/rootfs -xf -

# 复制示例 config.json
cp example/config.json /tmp/test-bundle/config.json
```

### 方式1：run 模式（create + start 一步完成）

```bash
cd /tmp/test-bundle
sudo /path/to/my-runc run test1
```

### 方式2：create + start 两步模式

```bash
# 终端1: 创建容器（init 进程阻塞在 exec.fifo）
cd /tmp/test-bundle
sudo /path/to/my-runc create test2

# 终端2: 启动容器（触发 exec.fifo，init 执行 execve）
sudo /path/to/my-runc start test2

# 查看状态
sudo /path/to/my-runc state test2

# 删除
sudo /path/to/my-runc delete test2
```

## 核心流程图

```
用户执行: my-runc create mycontainer
    │
    ├── loadSpec("config.json")              # 解析配置
    ├── createContainerObj("mycontainer")     # 创建 Container + stateDir
    ├── Mkfifo("exec.fifo")                  # 创建同步 FIFO
    ├── startInitProcess()                   # fork+exec 子进程
    │       │
    │       │  [子进程: /proc/self/exe init]
    │       │  已在新 namespace 中（由 Cloneflags 创建）
    │       │
    │       ├── setupRootfs()                # 挂载 /proc, /dev, /sys
    │       │     └── pivotRoot()            # 切换根文件系统
    │       ├── sethostname()                # 设置主机名
    │       ├── fifo.Write("0")              # ← 阻塞！等待 start
    │       │       │
    │       │  [用户执行: my-runc start mycontainer]
    │       │       │
    │       │  fifo 读取端打开 → Write 返回
    │       │       │
    │       └── syscall.Exec(用户程序)       # execve，替换进程
    │
    ├── saveState()                          # 写入 state.json
    └── 退出
```

## 下一步可以添加的功能

1. **cgroup 资源限制** — 在 `startInitProcess()` 之后将 pid 加入 cgroup
2. **capabilities drop** — 在 `initContainer()` 中 execve 之前 drop capabilities
3. **seccomp** — 在 execve 之前安装 BPF 过滤器
4. **user namespace** — 添加 uid/gid mapping 支持
5. **network namespace** — 支持 veth pair 网络配置
6. **hooks** — 在生命周期关键点执行用户自定义钩子
