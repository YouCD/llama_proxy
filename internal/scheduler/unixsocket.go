package scheduler

// unixsocket.go Unix socket 端点解析、监听者解析与探测地址推导。
//
// readiness_url 支持 unix:// scheme（如 unix:///run/llama/qwen.sock）：vLLM
// （--uds <path>，设置后 host/port 被忽略）与 llama-server（--host 以 .sock
// 结尾的主机名按 AF_UNIX 绑定，端口被忽略）都可把 HTTP 服务绑定到 Unix socket。
// 本文件为 Unix socket 提供与 TCP 对等的"就绪地址 → 监听端点 → 持有进程"解析
// 能力：
//   - unixSocketPath / readinessSocket 从 readiness_url 解析 socket 路径；
//   - unixListenInode 按 /proc/net/unix 找监听套接字 inode，再经 /proc/<pid>/fd
//     反查持有进程（与 TCP 的 /proc/net/tcp 解析同构）；
//   - unixProbeTarget 推导 socket 上的就绪探测地址（GET /v1/models）。

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"

	"llama_proxy/internal/config"
)

// unixSocketPath 从 readiness_url 解析 socket 路径；非 unix scheme、路径非
// 绝对路径或解析失败时返回空串。
//
// unix URL 的路径是"socket 路径 + 请求路径"（如 /run/x.sock/v1/models），
// 两段之间没有分隔符：从完整路径逐级向上寻找第一个本身是 socket 文件的路径
// 分量作为 socket 路径（socket 文件不是目录，其子路径不存在，切分点唯一）。
// 未找到（服务尚未启动，socket 文件未创建）时返回完整路径本身——此时本就
// 无监听者可解析；服务启动后 splitSocketFile 会在后续解析中自愈。
func unixSocketPath(readinessURL string) string {
	u, err := url.Parse(strings.TrimRight(readinessURL, "/"))
	if err != nil || u.Scheme != "unix" {
		return ""
	}
	if !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	return splitSocketFile(u.Path)
}

// splitSocketFile 将 unix URL 路径切分为 socket 路径：从完整路径逐级向上，
// 第一个本身是 socket 文件（S_IFSOCK）的路径分量即 socket 路径；未找到时
// 返回完整路径本身。幂等：对已切分的 socket 路径直接命中自身。
func splitSocketFile(p string) string {
	for cur := p; cur != "" && cur != "/"; cur = path.Dir(cur) {
		if st, err := os.Stat(cur); err == nil && st.Mode()&os.ModeSocket != 0 {
			return cur
		}
	}
	return p
}

// readinessSocket 解析 readiness_url 的监听端点：TCP 端口或 Unix socket 路径
// （二者互斥；都为零值表示无法解析，槽位退化为仅跟踪包装进程的传统行为）。
func readinessSocket(entry *config.ProcessConfig) (port int, unixPath string) {
	if entry == nil || entry.ReadinessURL == "" {
		return 0, ""
	}
	if p := unixSocketPath(entry.ReadinessURL); p != "" {
		return 0, p
	}
	return readinessPort(entry), ""
}

// unixListenInode 返回 /proc/net/unix 中指定路径处于监听状态套接字的 inode。
//
// 列语义（内核 net/unix/af_unix.c unix_seq_show）：第 4 列 Flags 在
// sk_state==TCP_LISTEN 时为 __SO_ACCEPTCON（0x10000，对应 TCP 的 st=0A），
// 第 6 列 St 对监听套接字（无对端连接）为 SS_UNCONNECTED（01），第 7 列
// Inode 与 /proc/<pid>/fd 的 socket:[N] 链接对应。路径列可能含空格，取前
// 7 列之后的整行剩余部分。
func unixListenInode(path string) (uint64, error) {
	data, err := os.ReadFile("/proc/net/unix")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		flags, st, inode, p, ok := parseUnixLine(line)
		if !ok || p != path || st != "01" || flags != "00010000" {
			continue
		}
		ino, err := strconv.ParseUint(inode, 10, 64)
		if err != nil || ino == 0 {
			continue
		}
		return ino, nil
	}
	return 0, fmt.Errorf("%w on unix socket %s", errNoListeningSocket, path)
}

// parseUnixLine 切分 /proc/net/unix 的一行：前 7 列以空白分隔（Flags/St/Inode
// 为第 4/6/7 列，inode 列可能带前导空格填充），路径列为第 7 列之后的整行剩余
// 部分（可能含空格）。
func parseUnixLine(line string) (flags, st, inode, path string, ok bool) {
	line = strings.TrimSpace(line)
	pos := 0
	for i := 0; i < 7; i++ {
		for pos < len(line) && line[pos] == ' ' {
			pos++
		}
		start := pos
		for pos < len(line) && line[pos] != ' ' {
			pos++
		}
		if pos == start {
			return "", "", "", "", false
		}
		switch i {
		case 3:
			flags = line[start:pos]
		case 5:
			st = line[start:pos]
		case 6:
			inode = line[start:pos]
		}
	}
	return flags, st, inode, strings.TrimSpace(line[pos:]), true
}

// resolveServerPIDUnix 返回在指定路径上处于监听状态的套接字持有进程 PID。
// 入参可能是"socket 路径 + 请求路径"的完整 URL 路径（槽位登记时服务尚未
// 启动、无法切分）：先 splitSocketFile 归一化，保证监听者启动后解析自愈。
func resolveServerPIDUnix(path string) (int, error) {
	path = splitSocketFile(path)
	inode, err := unixListenInode(path)
	if err != nil {
		return 0, err
	}
	pid, err := pidBySocketInode(inode)
	if err != nil {
		return 0, fmt.Errorf("%w on unix socket %s", errNoSocketOwner, path)
	}
	return pid, nil
}

// unixSocketGone 报告指定路径上是否已无监听套接字（入参归一化同
// resolveServerPIDUnix）。注意：进程退出后 socket 文件本身仍可能残留在磁盘上
// （与 TCP 端口随进程立即释放不同），残留文件的清理由
// freeOccupiedUnixSocket 负责。
func unixSocketGone(path string) bool {
	_, err := unixListenInode(splitSocketFile(path))
	return err != nil
}

// resolveSocketPID 解析监听端点（TCP 端口或 Unix socket 路径，unixPath 优先）
// 的真实服务进程 PID。
func resolveSocketPID(port int, unixPath string) (int, error) {
	if unixPath != "" {
		return resolveServerPIDUnix(unixPath)
	}
	if port > 0 {
		return resolveServerPID(port)
	}
	return 0, errNoListeningSocket
}

// socketListenerGone 报告监听端点是否已无监听者（端口与 socket 路径均为零值
// 时恒真）。
func socketListenerGone(port int, unixPath string) bool {
	if unixPath != "" {
		return unixSocketGone(unixPath)
	}
	return portListenerGone(port)
}

// describeSocketEndpoint 生成监听端点的可读描述，用于日志。
func describeSocketEndpoint(port int, unixPath string) string {
	if unixPath != "" {
		return "unix socket " + unixPath
	}
	return fmt.Sprintf("port %d", port)
}

// unixProbeTarget 由 unix:// 就绪地址推导 socket 上的探测目标：GET /v1/models。
// /v1/models 是 OpenAI 兼容服务的固定就绪端点（vLLM 与 llama-server 均提供），
// 其响应同时用于接管身份校验（servedModelMatches）。非 unix 地址原样返回。
func unixProbeTarget(readinessURL string) string {
	sp := unixSocketPath(readinessURL)
	if sp == "" {
		return readinessURL
	}
	return "unix://" + sp + "/v1/models"
}
