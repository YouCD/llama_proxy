package httpx

// unix.go 把 unix:// scheme 的请求路由到本地 Unix Domain Socket。
//
// vLLM（--uds <path>）与 llama-server（--host 以 .sock 结尾的主机名）都可以把
// HTTP 服务绑定到 Unix socket，调度器据此以 unix:///abs/path.sock 作为
// readiness_url。本文件提供识别 unix scheme 的 RoundTripper：unix URL 的路径
// 是"socket 路径 + 请求路径"（如 /run/x.sock/v1/models），两段之间没有分隔符，
// 解析规则为从完整路径逐级向上寻找第一个"本身是 socket 文件"的路径分量作为
// socket 路径，其余部分为请求路径（socket 文件不是目录，其子路径不存在，因此
// 切分点唯一，对任意请求路径 /v1/...、/metrics、自定义路径均成立）。
// 解析结果按 URL 路径缓存；socket 文件暂不存在（服务未启动）时不缓存，服务
// 起来后后续请求即可正常解析。
//
// 非 unix scheme 的请求委托给 Base（nil 时为 http.DefaultTransport）。

import (
	"context"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
)

// UnixTransport 把 URL scheme 为 unix 的请求路由到本地 Unix Domain Socket，
// 其余 scheme 委托给 Base。零值可用（Base 为 nil 时使用 http.DefaultTransport）。
type UnixTransport struct {
	Base    http.RoundTripper
	dialers sync.Map // socket 路径 -> *http.Transport（每 socket 一个连接池）
	targets sync.Map // URL 路径 -> unixTarget（socket 路径切分结果缓存）
}

// unixTarget 是 unix URL 路径的切分结果：socket 文件路径 + 请求路径。
type unixTarget struct {
	socketPath string
	apiPath    string
}

func (t *UnixTransport) base() http.RoundTripper {
	if t.Base != nil {
		return t.Base
	}
	return http.DefaultTransport
}

// RoundTrip 实现 http.RoundTripper：unix scheme 走本地 socket，其余委托 Base。
func (t *UnixTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL == nil || !strings.EqualFold(req.URL.Scheme, "unix") {
		return t.base().RoundTrip(req)
	}
	tgt := t.resolve(req.URL.Path)
	// 克隆请求并把 URL 改写为 http scheme 占位形式：实际连接由 socket 专属
	// transport 拨号，Host 头仅用于服务端路由/日志（vLLM 与 llama-server 不校验）。
	out := req.Clone(req.Context())
	u := *req.URL
	u.Scheme = "http"
	u.Host = "localhost"
	u.Path = tgt.apiPath
	u.RawPath = ""
	out.URL = &u
	return t.dialer(tgt.socketPath).RoundTrip(out)
}

// resolve 切分 unix URL 路径为 socket 路径 + 请求路径：从完整路径逐级向上，
// 第一个本身是 socket 文件（S_IFSOCK）的路径分量即 socket 路径。未找到
// （socket 文件尚未创建/已被清理）时把完整路径当作 socket 路径，让拨号错误
// （no such file or directory）暴露问题。
func (t *UnixTransport) resolve(urlPath string) unixTarget {
	if v, ok := t.targets.Load(urlPath); ok {
		return v.(unixTarget)
	}
	for p := urlPath; p != "" && p != "/"; p = path.Dir(p) {
		if st, err := os.Stat(p); err == nil && st.Mode()&os.ModeSocket != 0 {
			tgt := unixTarget{socketPath: p, apiPath: strings.TrimPrefix(urlPath, p)}
			if tgt.apiPath == "" {
				tgt.apiPath = "/"
			}
			t.targets.Store(urlPath, tgt)
			return tgt
		}
	}
	return unixTarget{socketPath: urlPath, apiPath: "/"}
}

// dialer 返回指定 socket 路径专属的传输层（懒创建、按路径缓存）：独立连接池、
// 禁用自动压缩（与代理共享 transport 的设置一致，避免 gzip 缓冲 SSE 流式响应）。
func (t *UnixTransport) dialer(socketPath string) http.RoundTripper {
	if v, ok := t.dialers.Load(socketPath); ok {
		return v.(*http.Transport)
	}
	tr := &http.Transport{
		DisableCompression: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
	}
	actual, _ := t.dialers.LoadOrStore(socketPath, tr)
	return actual.(*http.Transport)
}
