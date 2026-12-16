package main

import (
	"context"
	"errors"
	"flag"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"llama_proxy/internal/balancer"
	"llama_proxy/internal/config"
	"llama_proxy/internal/db"
	"llama_proxy/internal/events"
	"llama_proxy/internal/gpustats"
	"llama_proxy/internal/httpx"
	"llama_proxy/internal/model"
	"llama_proxy/internal/scheduler"
	"llama_proxy/internal/store"

	"github.com/youcd/toolkit/log"
)

func main() {
	yamlPath := flag.String("f", "", "path to YAML config file")
	flag.Parse()

	configPath := *yamlPath
	if configPath == "" {
		configPath = "config.yaml"
	}

	log.Init(&log.Config{Stdout: true})

	// 捕获 SIGINT / SIGTERM，用于优雅起停。提前到启动最前端创建，
	// 使后续启动步骤的日志统一使用 ctx（早期启动阶段也能捕获信号）。
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	yamlCfg, err := config.Load(configPath)
	if err != nil {
		log.WithCtx(ctx).Fatalf("load yaml config %s: %v", configPath, err)
	}

	cfg := yamlCfg.ToLegacy()
	log.SetLogLevel(cfg.LogLevel)
	if len(yamlCfg.Backends.List) == 0 && !yamlCfg.HasScheduling() {
		log.WithCtx(ctx).Fatal("no enabled backend in backends.list")
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		log.WithCtx(ctx).Fatalf("mkdir data dir: %v", err)
	}

	database, st := initStoreAndDB(ctx, yamlCfg, cfg)
	defer func() { _ = db.CloseDatabase(database) }()

	// 调度模式下本地 background 进程会作为动态节点加入代理池，因此即使 backends.list 为空也要建 balancer。
	var backendBalancer *balancer.Balancer
	if yamlCfg.HasWeightedBackends() || yamlCfg.HasScheduling() {
		backendBalancer = balancer.New(yamlCfg.Backends.List, yamlCfg.Backends.Strategy)
		// 池初始化/变更（如本地 background 节点入池/出池）时打印各池成员、权重与 strategy。
		backendBalancer.SetLogger(func(format string, args ...any) {
			log.WithCtx(ctx).Infof(format, args...)
		})
		backendBalancer.LogPools()
	}

	s := newServer(yamlCfg, cfg, st, backendBalancer)
	st.Active = func() int64 { return s.active.Load() } // 在途请求计数供 Store 统计与调度器排空使用

	setupScheduler(ctx, s, yamlCfg, configPath)
	// GPU 性能轮询（nvidia-smi，间隔可配 proxy.gpu_sample_interval_seconds，默认 1s）：
	// 无 GPU / nvidia-smi 缺失时返回 available=false，前端据此隐藏面板，不影响其余功能。
	gpuPoller := gpustats.NewPoller(time.Duration(yamlCfg.Proxy.GPUSampleInterval) * time.Second)
	gpuPoller.OnTick(s.pushGpuEvent)
	// coding 模型性能指标作为 GPU 采样的 sidecar 同频采集（共用 gpu_sample_interval_seconds），
	// 结果挂在快照 model 字段随 SSE 推送。
	gpuPoller.SetSidecar(s.collectCodingModelMetrics)
	s.gpu = gpuPoller
	gpuPoller.Start(ctx)
	go st.CleanupLoop(ctx)
	// 配置文件动态加载：变更时热更新可动态项，不可热更新项保留旧值并提示重启。
	go watchConfig(ctx, s, configPath)
	if s.scheduler != nil {
		go func() {
			if err := s.scheduler.Start(ctx); err != nil {
				log.WithCtx(ctx).Fatalf("scheduler start: %v", err)
			}
		}()
		go s.scheduler.Loop(ctx)
		go s.syncLocalBackendNodesLoop(ctx)
	}
	// 定时广播完整统计快照给 SSE 订阅者，取代前端轮询。
	go s.broadcastStatsLoop()
	if s.scheduler != nil {
		go s.broadcastSchedulerLoop()
	}

	backendCount := 0
	if s.balancer != nil {
		backendCount = s.balancer.Len()
	}
	log.WithCtx(ctx).Infof("llama_proxy listening on %s, backends=%d", cfg.ListenAddr, backendCount)
	runServer(ctx, cancel, s, cfg)
}

// initStoreAndDB 打开并初始化数据库与请求存储（失败即 Fatal）。
func initStoreAndDB(ctx context.Context, yamlCfg *config.YAMLConfig, cfg config.Config) (db.Database, *store.Store) {
	database, err := db.NewDatabase(yamlCfg.Database, cfg.DataDir, cfg.LogLevel)
	if err != nil {
		log.WithCtx(ctx).Fatalf("open db: %v", err)
	}
	if err := db.InitDB(database, yamlCfg.Database.Type); err != nil {
		log.WithCtx(ctx).Fatalf("init db: %v", err)
	}
	st := store.New(database, cfg.DataDir, cfg.RetentionDays)
	st.SetCleanupDBRecords(cfg.CleanupDBRecords)
	if err := st.Normalize(); err != nil {
		log.WithCtx(ctx).Fatalf("normalize db: %v", err)
	}
	if err := st.RepairStuckRequests(); err != nil {
		log.WithCtx(ctx).Infof("repair stuck requests failed: %v", err)
	}
	return database, st
}

// newServer 组装代理 Server（共享 HTTP 客户端、事件中心与初始配置快照）。
func newServer(yamlCfg *config.YAMLConfig, cfg config.Config, st *store.Store, backendBalancer *balancer.Balancer) *Server {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    true,
	}
	s := &Server{
		cfg:            cfg,
		yamlCfg:        yamlCfg,
		store:          st,
		balancer:       backendBalancer,
		staticBackends: yamlCfg.Backends.List,
		inflight:       make(map[string]*inflightInfo),
		// 不设 client.Timeout：代理请求超时经 Server.requestTimeout 包装请求 ctx（可热更新）。
		// 改共享 client 字段与在途 client.Do 并发竞争，不可热改。
		// UnixTransport 层把 unix:// 地址（vLLM --uds / llama-server --host *.sock 的
		// 就绪与转发地址）路由到本地 Unix socket，其余 scheme 经 Base 照常转发。
		client:    &http.Client{Transport: &httpx.UnixTransport{Base: transport}},
		hub:       events.New(),
		startedAt: time.Now(),
	}
	s.requestTimeout.Store(int64(cfg.RequestTimeout))
	return s
}

// setupScheduler 装配进程调度子系统：仅在配置了 scheduling 时启用，否则保持纯转发。
func setupScheduler(ctx context.Context, s *Server, yamlCfg *config.YAMLConfig, configPath string) {
	if !yamlCfg.HasScheduling() {
		return
	}
	sc := yamlCfg.Scheduling
	sched := scheduler.New(sc, sc.Lease.CodingIdleTimeout, sc.Switch, s.client)
	sched.SetActiveCount(func() int64 { return s.active.Load() })
	// 模型进程不随代理退出而杀：重启后 tryAdopt 检测并接管，不重新加载。
	sched.SetKeepOnShutdown(true)
	// 重启状态文件：退出时持久化当前模式与进程 PID，下次启动按状态恢复
	// （重启前是什么样，重启后还是什么样）。
	stateFile := sc.StateFile
	if stateFile == "" {
		stateFile = filepath.Join(filepath.Dir(configPath), "scheduler.state.json")
	}
	sched.SetStateFile(stateFile)
	s.scheduler = sched
	log.WithCtx(ctx).Infof("process scheduler enabled: models=%d default_background_group=%s coding_idle_timeout=%s drain=%s kill=%s startup=%s",
		len(sc.Models), strings.Join(sc.DefaultBackgroundGroup(), ","), sc.Lease.CodingIdleTimeout, sc.Switch.DrainTimeout, sc.Switch.KillTimeout, sc.Switch.StartupTimeout)
}

// broadcastStatsLoop 定时广播完整统计快照给 SSE 订阅者，取代前端轮询。
func (s *Server) broadcastStatsLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		// 广播窗口与 HTTP API 默认窗口一致（最近 24 小时）：
		// 零值时间会被 GetStats 当作不限窗口且时长按 1s 兜底，
		// 会把 requests_per_minute 等速率指标算成 全生命周期总量×60。
		base := model.RequestFilter{}
		base.TimeFrom, base.TimeTo = s.store.EffectiveWindow(base, 24)
		// 普通统计
		stats, err := s.store.GetStats(base)
		if err != nil {
			continue
		}
		stats["uptime_seconds"] = int(time.Since(s.startedAt).Seconds())
		s.hub.BroadcastWithType("stats", stats)
		// LLM 统计（只包含 chat_completions，同一时间窗口）
		llmFilter := base
		llmFilter.ChatCompletionsOnly = true
		llmStats, err := s.store.GetStats(llmFilter)
		if err != nil {
			continue
		}
		s.hub.BroadcastWithType("llmStats", llmStats)
	}
}

// broadcastSchedulerLoop 定时广播调度器状态快照给 SSE 订阅者。
func (s *Server) broadcastSchedulerLoop() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		status := s.schedulerStatus()
		s.hub.BroadcastWithType("scheduler", status)
	}
}

// runServer 启动 HTTP 服务并阻塞至退出信号：优雅起停时先断开 SSE 长连接并打断在途
// 代理请求（LLM 长流），避免 Shutdown 傻等监控页面连接 / 在途请求直到超时。
func runServer(ctx context.Context, cancel context.CancelFunc, s *Server, cfg config.Config) {
	server := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: s,
		// 限制读取请求头的时长，防 Slowloris 式慢速攻击（G112）。
		ReadHeaderTimeout: 30 * time.Second,
	}
	server.RegisterOnShutdown(s.cancelAllSSE)
	server.RegisterOnShutdown(s.cancelAllProxy)
	serverErr := make(chan error, 1)
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
		close(serverErr)
	}()

	select {
	case err := <-serverErr:
		if err != nil {
			log.WithCtx(ctx).Fatalf("server failed: %v", err)
		}
	case <-ctx.Done():
		// 收到退出信号：打断在途请求与 SSE 长连接，停止接收新连接，handler 立即返回。
		log.WithCtx(ctx).Infof("shutdown signal received, cancelling in-flight requests and SSE connections")
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer shutdownCancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.WithCtx(ctx).Infof("graceful shutdown error: %v", err)
		}
		if s.scheduler != nil {
			s.scheduler.Shutdown()
		}
		cancel()
		log.WithCtx(ctx).Infof("shutdown complete")
	}
}
