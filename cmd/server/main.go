// main.go traework2api 入口：加载配置 → 构建 pool → 起 HTTP 服务。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"traework2api/internal/auth"
	"traework2api/internal/panel"
	"traework2api/internal/pool"
	"traework2api/internal/prompt"
	"traework2api/internal/reqlog"
	"traework2api/internal/scheduler"
	"traework2api/internal/server"
	"traework2api/internal/session"
	"traework2api/internal/upstream"
	"traework2api/internal/usage"
)

// appVersion 面板版本，透出到 /panel/api/overview 的 version（与 workbuddy2api-panel 同口径）。
// 本地构建/源码跑显示 dev；发版由 CI 用 -X main.appVersion=<tag 版本> 注入。
var appVersion = "dev"

// limitsOf 把配置翻成池参数（唯一转换点：启动与热改走同一个函数，不会两处漂移）。
func limitsOf(c *Config) pool.Limits {
	return pool.Limits{
		MaxInFlight:        c.Pool.MaxInFlight,
		BreakerThreshold:   c.Pool.BreakerThreshold,
		BreakerCooldown:    c.BreakerCooldownDur,
		BreakerCooldownMax: c.BreakerCooldownMaxD,
		DegradeThreshold:   c.Pool.DegradeThreshold,
		DegradeCooldown:    c.DegradeCooldownDur,
		DegradeCooldownMax: c.DegradeCooldownMaxD,
		IdleWeightPerHour:  c.Pool.IdleWeightPerHour,
		IdleWeightMax:      c.Pool.IdleWeightMax,
		ExpiringSoon:       c.ExpiringSoonDur,
		PlanCooldown:       c.PlanCreditDur,
		SoftCooldown:       c.SoftRateDur,
		SoftCooldownMax:    c.SoftRateMaxDur,
	}
}

// applyUpstream 出站身份与超时（启动与热改共用）。
func applyUpstream(up *upstream.Client, c *Config) {
	up.SetTimeouts(
		time.Duration(c.Upstream.TimeoutSeconds)*time.Second,
		time.Duration(c.Upstream.HeaderTimeoutSeconds)*time.Second,
		time.Duration(c.Upstream.IdleTimeoutSeconds)*time.Second,
	)
	upstream.SetIdentity(c.Upstream.UserAgent, c.Upstream.ClientVersion)
	// 换票 client_id：留空回落内置 TRAE.stable；热改后下一枚票立刻用新值。
	up.SetClientID(c.Upstream.ClientID)
	upstream.SetDevice(c.Upstream.DeviceBrand, c.Upstream.OsVersion)
	// TLS 指纹：空 = 内置默认（chrome_133）。值非法只记日志不拦启动 ——
	// 这一层是「更像客户端」的增强，不该成为起不来的单点。
	if err := upstream.SetTLSFingerprint(c.Upstream.TLSFingerprint); err != nil {
		log.Printf("[upstream] TLS 指纹配置无效，沿用当前档位（%s）: %v", upstream.TLSFingerprintName(), err)
	}
	// agent 基址：显式配置优先，留空回落内置常量；两者都只是「兜底」——
	// domains.go 的自动发现一旦拿到结果就覆盖它们（见 Client.effectiveAgentBase）。
	// 这里**必须显式写回**（不能只在非空时赋值）：否则面板里清空该项后，旧值会留在
	// 结构体里，用户以为清掉了其实没有。写侧走 SetAgentHosts：请求路径在并发读这两个
	// 字段（applyUpstream 是热路径，配置一改就调）。
	cn, intl := c.Upstream.AgentHost, c.Upstream.AgentHostIntl
	if cn == "" {
		cn = upstream.AgentHost
	}
	if intl == "" {
		intl = upstream.AgentHostIntl
	}
	up.SetAgentHosts(cn, intl)
}

// usagePathFor 由 state 文件路径推出用量台账路径：同目录、文件名 usage.json。
// 这样 config 里改 state_file 时用量数据跟着走，不用多加一个配置项。
func usagePathFor(stateFile string) string { return stateSibling(stateFile, "usage.json") }

// requestArchiveDir 请求归档目录：显式配置优先，否则 state 文件同级的 requests/。
func requestArchiveDir(cfg *Config) string {
	if d := cfg.Logging.RequestArchiveDir; d != "" {
		return d
	}
	return stateSibling(cfg.StateFile, "requests")
}

// stateSibling 返回与 state 文件同目录的指定文件名路径（相对路径场景回落当前目录）。
func stateSibling(stateFile, name string) string {
	dir := filepath.Dir(stateFile)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}

func main() {
	cfgPath := flag.String("config", "config.json", "path to config json")
	flag.Parse()

	logs := panel.NewRing(400)
	log.SetOutput(io.MultiWriter(os.Stderr, logs))

	// 首次运行自动落一份推荐配置（后面改配置就有文件可编辑/可版本化）。
	if *cfgPath != "" {
		if _, statErr := os.Stat(*cfgPath); os.IsNotExist(statErr) {
			key, err := WriteDefault(*cfgPath)
			if err != nil {
				log.Printf("生成默认配置 %s 失败（继续用内置默认值）: %v", *cfgPath, err)
			} else {
				log.Printf("首次运行：已生成默认配置 %s（已随机生成 api_key）", *cfgPath)
				// 密钥只写 stderr，不进日志环：面板的日志视图里不该出现可用于登录的密钥
				// （环里的脱敏规则是兜底，不是许可）。journalctl / 终端里能看到。
				fmt.Fprintf(os.Stderr, "api_key = %s   （写在 %s 的 api_key 里，也可在面板里改）\n", key, *cfgPath)
			}
		}
	}
	cfg, err := Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	auths, err := auth.LoadDir(cfg.AuthDir)
	if err != nil {
		log.Fatalf("load auths: %v", err)
	}
	log.Printf("loaded %d account(s) from %s", len(auths), cfg.AuthDir)

	var cfgMu sync.Mutex

	p := pool.New(cfg.StateFile)
	p.ApplyLimits(limitsOf(cfg))
	p.SyncToDir(auths) // 对齐：剔除 state.json 中已删除 auth 文件的幽灵账号
	// 这里以前会把「只有 accessToken、没有 refreshToken」的号一启动就全下线。加号改成 Token
	// 直存之后（参考项目 src/auth.py:1760 add_account），那种号是**正常号**：ug 族接口
	// （签到/积分）只认 Authorization 里的 Cloud-IDE-JWT，refreshToken 只是给换票用的可选字段。
	// 所以不再扫、不再自动下线——否则刚从面板加进来的号会被自己踢出池子。

	// 用量台账：进程内累计 + 防抖原子落盘，面板「用量」视图读它。
	usagePath := usagePathFor(cfg.StateFile)
	rec := usage.New(usagePath)
	rec.Start()
	defer rec.Stop()
	// 真实积分采样：上游把积分记在**账号**上、不记在请求上（见 internal/usage/credit.go），
	// 每次额度查询是唯一能拿到「已用积分」的时机，所以挂在池子的额度写入上——调度器的
	// 定时刷新与面板「刷新额度」两条路径都会走到这里，不用各接一遍。
	p.SetBalanceHook(func(uid string, b pool.Balance) {
		// 优先上游的小数已用量（b.Used）：Total-Remain 只有整数分辨率，0.0003 分会被
		// 截成 0，采样恒等 0 就永远算不出真实积分。只有上游没给小数时才回退整数差值。
		used, unit := b.Used, "credit"
		if used <= 0 {
			used = float64(b.Total - b.Remain)
		}
		if b.Unit == "usd" {
			used, unit = b.UsedUSD, "usd"
		}
		rec.SampleCredit(uid, used, unit, time.Now())
	})
	log.Printf("[usage] 用量台账 %s（%s）", usagePath, rec.Describe())

	// 请求记录：内存指标 + 可选 JSONL 归档（面板「运行日志」页的请求记录）。
	// 归档目录缺省为 state 文件同级的 requests/（改 state_file 即跟着搬）。
	rlog := reqlog.New(reqlog.Config{
		Dir:           requestArchiveDir(cfg),
		Enabled:       cfg.Logging.RequestArchiveEnabled,
		RetentionDays: cfg.Logging.RequestArchiveRetentionDays,
		MaxBytes:      int64(cfg.Logging.RequestArchiveMaxMB) << 20,
	})
	defer rlog.Close()
	if cfg.Logging.RequestArchiveEnabled {
		log.Printf("[reqlog] 请求归档 %s（保留 %d 天 / 上限 %d MB）", requestArchiveDir(cfg),
			cfg.Logging.RequestArchiveRetentionDays, cfg.Logging.RequestArchiveMaxMB)
	} else {
		log.Printf("[reqlog] 请求记录仅存内存（最近 100 条）；开启 logging.request_archive_enabled 可跨重启保留")
	}

	up := upstream.New()
	applyUpstream(up, cfg)

	// 会话粘性：同一会话的多轮请求粘同一账号（上游 prompt 缓存命中）。
	sess := session.New(session.Config{
		Enabled:    cfg.SessionSticky.Enabled,
		TTL:        cfg.SessionTTL,
		GCInterval: cfg.SessionGCInterval,
	})
	defer sess.Stop()

	// pn 先声明：scheduler 的探活回调与面板的 SaveConfig 闭包都要用，赋值在下面。
	var pn *panel.Panel
	sch := scheduler.New(scheduler.Config{
		Pool:                   p,
		Upstream:               up,
		CheckinHours:           cfg.Schedule.CheckinHours,
		KeepaliveHours:         cfg.Schedule.KeepaliveHours,
		CheckinEnabled:         cfg.Schedule.CheckinEnabled,
		KeepaliveEnabled:       cfg.Schedule.KeepaliveEnabled,
		BalanceRefreshInterval: cfg.BalanceRefreshInt,
		ProbeCredential:        func(a *auth.Auth) error { return pn.ProbeCredential(a) },
	})

	h := server.NewHandler(server.Config{
		Pool:              p,
		Upstream:          up,
		APIKey:            cfg.APIKey,
		DefaultModel:      cfg.DefaultModel,
		PromptMode:        cfg.Prompt.Mode,
		PromptText:        cfg.PromptText,
		MaxFunction:       cfg.Upstream.MaxFunction,
		Session:           sess,
		Usage:             rec,
		RequestLog:        rlog,
		RequestClientInfo: cfg.Logging.RequestClientInfo,
	})
	h.ApplyModelSettings(serverModelSettings(panelModelSettings(cfg)))

	// 监听做成热项：显式 net.Listen 而不是 ListenAndServe，改配置时换一条监听、
	// 在途连接不受影响，不用重启进程。serveOn 在 SaveConfig 里也会用到。
	var lnMu sync.Mutex
	var ln net.Listener
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	serveOn := func(addr string) error {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		lnMu.Lock()
		old := ln
		ln = l
		lnMu.Unlock()
		if old != nil {
			_ = old.Close() // 旧监听停掉；已建立的在途连接继续跑完
		}
		go func() {
			if err := srv.Serve(l); err != nil && err != http.ErrServerClosed {
				log.Printf("http: %v", err)
			}
		}()
		host := addr
		if strings.HasPrefix(host, ":") {
			host = "127.0.0.1" + host
		}
		log.Printf("traework2api listening on %s (api_key=%v) panel http://%s/panel/", addr, cfg.APIKey != "", host)
		return nil
	}

	pn = panel.New(panel.Config{
		Pool:      p,
		Upstream:  up,
		Scheduler: sch,
		AuthDir:   cfg.AuthDir,
		APIKey:    cfg.APIKey,
		BindAll:   bindsAllInterfaces(cfg.Listen),
		Version:   appVersion,
		Logs:      logs,
		Models:    h.Models,
		// 模型页要的是**全量**目录（含已关闭项）：沿用 /v1/models 那份过滤表的话，
		// 关掉的模型会从面板里消失，那个开关就再也点不回来了。
		ModelCatalog:  h.ModelCatalog,
		ModelSettings: func() panel.ModelSettings { return panelModelSettings(cfg) },
		// 保存模型开关/映射：和别的配置一样走 Clone → 改 → normalize → 落盘 → 生效，
		// 中途任何一步失败都不动内存里的 cfg，面板下次读到的还是旧值。
		SaveModelSettings: func(s panel.ModelSettings) ([]string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			next := cfg.Clone()
			// make 而不是 append(nil, …)：没关任何模型时也要落成 []，别写成 null
			// （老版本文件里就有 "disabled": null，面板和 normalize 虽然都吃得住，但看着像坏了）。
			next.Models.Disabled = make([]string, 0, len(s.Disabled))
			next.Models.Disabled = append(next.Models.Disabled, s.Disabled...)
			next.Models.Aliases = map[string]string{}
			for k, v := range s.Aliases {
				next.Models.Aliases[k] = v
			}
			if err := next.normalize(); err != nil {
				return nil, err
			}
			path := *cfgPath
			if path == "" {
				path = "config.json"
			}
			if err := SaveFile(path, next); err != nil {
				return nil, err
			}
			*cfg = *next
			h.ApplyModelSettings(serverModelSettings(panelModelSettings(next)))
			return nil, nil
		},
		// 模型测速：打本进程自己的 /v1/chat/completions（走完整链路，不是直连上游）。
		TestModel:  panelModelTest(cfg),
		Usage:      rec,
		RequestLog: rlog,
		// 配置页的「填入内置默认」按钮用它：默认稿要能在浏览器里填进文本框再改。
		DefaultPrompt: prompt.Default,
		ConfigPath:    *cfgPath,
		LoadConfig: func() (any, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			// 如实回显整份配置（含 api_key）：面板显示的就是 config.json 的内容。
			return cfg.Clone(), nil
		},
		SaveConfig: func(raw []byte) ([]string, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			next, err := ParseBody(cfg, raw)
			if err != nil {
				return nil, err
			}
			path := *cfgPath
			if path == "" {
				path = "config.json"
			}
			if err := SaveFile(path, next); err != nil {
				return nil, err
			}
			oldListen := cfg.Listen // 换监听要拿改之前的值比对，*cfg = *next 之后两者必然相等
			*cfg = *next
			// 全量热生效：配置项没有「改了要重启」的，保存即生效。
			p.ApplyLimits(limitsOf(next))
			h.ApplyRuntime(server.Runtime{
				DefaultModel: next.DefaultModel,
				PromptMode:   next.Prompt.Mode,
				PromptText:   next.PromptText,
				MaxFunction:  next.Upstream.MaxFunction,
				APIKey:       next.APIKey,
			})
			// 整份配置文件保存时 models 段也可能被直接编辑，一并热生效。
			h.ApplyModelSettings(serverModelSettings(panelModelSettings(next)))
			pn.ApplyAPIKey(next.APIKey) // 面板自己也认新密钥，否则保存完就把自己挡在门外
			applyUpstream(up, next)
			sess.Apply(session.Config{
				Enabled:    next.SessionSticky.Enabled,
				TTL:        next.SessionTTL,
				GCInterval: next.SessionGCInterval,
			})
			sch.Apply(scheduler.Config{
				Pool:                   p,
				Upstream:               up,
				CheckinHours:           next.Schedule.CheckinHours,
				KeepaliveHours:         next.Schedule.KeepaliveHours,
				CheckinEnabled:         next.Schedule.CheckinEnabled,
				KeepaliveEnabled:       next.Schedule.KeepaliveEnabled,
				BalanceRefreshInterval: next.BalanceRefreshInt,
				ProbeCredential:        func(a *auth.Auth) error { return pn.ProbeCredential(a) },
			})
			rlog.Apply(reqlog.Config{
				Dir:           requestArchiveDir(next),
				Enabled:       next.Logging.RequestArchiveEnabled,
				RetentionDays: next.Logging.RequestArchiveRetentionDays,
				MaxBytes:      int64(next.Logging.RequestArchiveMaxMB) << 20,
			})
			if err := rec.SetPath(usagePathFor(next.StateFile)); err != nil {
				log.Printf("[usage] 台账热切换失败: %v", err)
			}
			if err := p.SetStateFile(next.StateFile); err != nil {
				log.Printf("[pool] 状态文件热切换失败: %v", err)
			}
			pn.SetAuthDir(next.AuthDir)
			up.SetHostDiscovery(next.Upstream.HostDiscovery,
				time.Duration(next.Upstream.HostDiscoveryHours)*time.Hour)
			h.SetRequestClientInfo(next.Logging.RequestClientInfo)
			if next.Listen != oldListen {
				if err := serveOn(next.Listen); err != nil {
					return []string{"listen"}, fmt.Errorf("监听 %s 失败: %w", next.Listen, err)
				}
			}
			return nil, nil
		},
	})
	h.MountPanel(pn)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go sch.Run(ctx)
	// 启动补跑：排程定在 9 点而进程 10 点才起来是常态，不补跑等于当天整天不签。
	go sch.CatchUp()
	// agent 基址的动态发现（TNC get_domains/v5）：首轮在后台跑，不阻塞启动；
	// 失败或关掉都只是回落常量，不影响出流。见 internal/upstream/domains.go。
	up.StartHostDiscovery(ctx, cfg.Upstream.HostDiscovery,
		time.Duration(cfg.Upstream.HostDiscoveryHours)*time.Hour)

	if err := serveOn(cfg.Listen); err != nil {
		log.Fatalf("listen %s: %v", cfg.Listen, err)
	}

	<-ctx.Done()
	lnMu.Lock()
	l := ln
	lnMu.Unlock()
	if l != nil {
		_ = l.Close()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	log.Printf("bye")
}

// panelModelSettings 配置里的 models 段 → 面板契约。
// panel 与 server 各有一份同形结构（两者互不 import），转换只放在这个装配层：
// 任一侧都不该为了「传一个设置」去依赖另一侧。
func panelModelSettings(c *Config) panel.ModelSettings {
	// Disabled 用 make 而不是 append([]string(nil), …)：没关过任何模型时也回 []，
	// 别让面板和客户端拿到 null（它们都要遍历这份列表）。
	out := panel.ModelSettings{Disabled: make([]string, 0, len(c.Models.Disabled)), Aliases: map[string]string{}}
	out.Disabled = append(out.Disabled, c.Models.Disabled...)
	for k, v := range c.Models.Aliases {
		out.Aliases[k] = v
	}
	return out
}

// serverModelSettings 面板提交的设置 → 网关契约。
func serverModelSettings(s panel.ModelSettings) server.ModelSettings {
	out := server.ModelSettings{Disabled: make([]string, 0, len(s.Disabled)), Aliases: map[string]string{}}
	out.Disabled = append(out.Disabled, s.Disabled...)
	for k, v := range s.Aliases {
		out.Aliases[k] = v
	}
	return out
}
