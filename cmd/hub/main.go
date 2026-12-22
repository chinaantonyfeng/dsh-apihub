package main

import (
	cryptorand "crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/chinaantonyfeng/dsh-apihub/internal/admin"
	"github.com/chinaantonyfeng/dsh-apihub/internal/config"
	"github.com/chinaantonyfeng/dsh-apihub/internal/crypto"
	"github.com/chinaantonyfeng/dsh-apihub/internal/proxy"
	"github.com/chinaantonyfeng/dsh-apihub/internal/store"
)

// deps 实现 proxy.Deps。
type deps struct {
	s   *store.Store
	box *crypto.Box
}

func (d *deps) AgentByToken(plain string) (int64, bool) { return d.s.AgentByToken(plain) }

func (d *deps) AllowedModels(aid int64) ([]int64, bool) { return d.s.AllowedModels(aid) }

func (d *deps) DefaultModelFor(aid int64) (int64, bool) { return d.s.DefaultModelFor(aid) }

func (d *deps) DefaultModelName(aid int64) (string, bool) { return d.s.DefaultModelName(aid) }

func (d *deps) FindModel(name string) ([]proxy.ModelRef, error) {
	ms, err := d.s.FindModelByDisplay(name)
	if err != nil {
		return nil, err
	}
	out := make([]proxy.ModelRef, 0, len(ms))
	for _, m := range ms {
		out = append(out, proxy.ModelRef{
			ModelRowID: m.ID, ChannelID: m.ChannelID, UpstreamID: m.ModelID,
			DisplayName: m.DisplayName, Protocol: m.ChannelProto, BaseURL: m.BaseURL, APIKeyEnc: m.APIKeyEnc,
		})
	}
	return out, nil
}

func (d *deps) DecryptKey(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	return d.box.Decrypt(enc)
}

func (d *deps) RecordUsage(agentID int64, modelName string, channelID int64,
	promptTk, completionTk, latencyMs, status int, errMsg string) {
	d.s.RecordUsage(&store.UsageRow{
		AgentID: agentID, ModelName: modelName, ChannelID: channelID,
		PromptTk: promptTk, CompletionTk: completionTk, LatencyMs: latencyMs, Status: status, ErrMsg: errMsg,
	})
}

// countingWriter 记录是否已开始写响应（failover 判断用）。
type countingWriter struct {
	http.ResponseWriter
	written bool
	status  int
}

func (c *countingWriter) WriteHeader(code int) {
	if !c.written {
		c.status = code
		c.written = true
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *countingWriter) Write(b []byte) (int, error) {
	if !c.written {
		c.status = 200
		c.written = true
	}
	return c.ResponseWriter.Write(b)
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *countingWriter) Written() bool { return c.written }

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil {
		log.Fatalf("创建数据目录失败: %v", err)
	}

	// 管理令牌：未指定则读/生成 token 文件
	if cfg.AdminTok == "" {
		tokFile := filepath.Join(filepath.Dir(cfg.DBPath), "hub.tok")
		if b, err := os.ReadFile(tokFile); err == nil && len(b) > 0 {
			cfg.AdminTok = string(b)
		} else {
			t, err := randomToken()
			if err != nil {
				log.Fatalf("生成管理令牌失败: %v", err)
			}
			if err := os.WriteFile(tokFile, []byte(t), 0o600); err != nil {
				log.Fatalf("写管理令牌失败: %v", err)
			}
			cfg.AdminTok = t
			log.Printf("已生成管理令牌，保存在 %s", tokFile)
		}
		cfg.AdminTok = trimNL(cfg.AdminTok)
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	defer st.Close()

	box, err := crypto.New(cfg.KeyFile)
	if err != nil {
		log.Fatalf("初始化加密模块失败: %v", err)
	}

	// 预置管理员账号（首次启动，可选）。密码从环境变量或数据目录下的 hub.pw 读，不硬编码进源码。
	// 网关本身只认管理令牌；账号仅用于可选的 /admin/api/login 会话登录。
	if !st.HasUsers() {
		user := os.Getenv("HUB_ADMIN_USER")
		if user == "" {
			user = "admin"
		}
		pass := os.Getenv("HUB_ADMIN_PASS")
		if pass == "" {
			pwFile := filepath.Join(filepath.Dir(cfg.DBPath), "hub.pw")
			if b, err := os.ReadFile(pwFile); err == nil && len(b) > 0 {
				pass = trimNL(string(b))
			}
		}
		if pass != "" {
			st.EnsureUser(user, pass)
			log.Printf("已建管理员账号: %s", user)
		} else {
			log.Printf("未设 HUB_ADMIN_PASS 且无 hub.pw，跳过建账号（管理令牌仍可用）")
		}
	}
	st.PurgeExpiredSessions()

	d := &deps{s: st, box: box}
	ph := &proxy.Handler{D: d}

	mux := http.NewServeMux()

	// ---- 网关端点（智能体接入）----
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		ph.ServeChat(&countingWriter{ResponseWriter: w}, r)
	})
	mux.HandleFunc("/v1/responses", func(w http.ResponseWriter, r *http.Request) {
		ph.ServeResponses(&countingWriter{ResponseWriter: w}, r)
	})
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		ph.ServeMessages(&countingWriter{ResponseWriter: w}, r)
	})

	// 模型清单（按令牌 ACL 过滤）
	// count_tokens：Claude Code 启动/长会话会调它估上下文（Anthropic 官方端点）。
	// 中转层本地估算：字符数/4（英文）与 /1.6（中文）混合近似，误差 ±20% 够用——
	// 它只影响 UI 上的上下文条，不影响生成。
	mux.HandleFunc("/v1/messages/count_tokens", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "method_not_allowed", "message": "只接受 POST"}})
			return
		}
		if _, ok := d.AgentByToken(extractToken(r)); !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_api_key", "message": "令牌无效"}})
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		var req struct {
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			System json.RawMessage `json:"system"`
		}
		json.Unmarshal(body, &req)
		total := 0
		count := func(raw json.RawMessage) {
			if len(raw) == 0 {
				return
			}
			var s string
			if json.Unmarshal(raw, &s) == nil {
				total += len(s)
				return
			}
			total += len(raw) / 2
		}
		count(req.System)
		for _, m := range req.Messages {
			count(m.Content)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"input_tokens": total / 3})
	})

	// /v1/completions（OpenAI legacy）：部分上游兼容，做薄中转。
	mux.HandleFunc("/v1/completions", func(w http.ResponseWriter, r *http.Request) {
		ph.ServeChat(&countingWriter{ResponseWriter: w}, r)
	})

	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		aid, ok := d.AgentByToken(extractToken(r))
		if !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "令牌无效或已吊销", "type": "invalid_api_key", "code": "invalid_api_key"}})
			return
		}
		list := make([]map[string]any, 0)
		// ListModels(true) 会把「渠道被停用」的模型也标成 enabled=false，必须用它，
		// 否则停用渠道的模型仍会出现在目录里。
		all, _ := st.ListModels(true)
		allowed, hasACL := st.AllowedModels(aid)
		seen := map[string]bool{}
		for _, m := range all {
			if !m.Enabled {
				continue
			}
			if hasACL {
				pass := false
				for _, a := range allowed {
					if a == m.ID {
						pass = true
						break
					}
				}
				if !pass {
					continue
				}
			}
			name := m.DisplayName
			if name == "" {
				name = m.ModelID
			}
			// 同一模型登记在多个渠道（如 Chat 与 Anthropic 各一条）时，对外只暴露一个 id；
			// 具体走哪条渠道由网关按「同协议优先 + priority」选择。
			if seen[name] {
				continue
			}
			seen[name] = true
			list = append(list, map[string]any{"id": name, "object": "model",
				"created": 1700000000, "owned_by": "apihub"})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": list})
	})

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true,"service":"apihub"}`))
	})

	// ---- 管理面（仅 REST API；不带 Web 控制台与对话台）----
	as := &admin.Server{S: st, Box: box, AdminTok: cfg.AdminTok}
	as.Routes(mux)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           logMW(mux),
		ReadHeaderTimeout: 20 * time.Second,
	}

	go func() {
		log.Printf("模型枢纽启动: http=%s  db=%s", cfg.Addr, cfg.DBPath)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("服务启动失败: %v", err)
		}
	}()

	// 优雅退出
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	log.Println("正在退出…")
	srv.Close()
}

func extractToken(r *http.Request) string {
	a := r.Header.Get("Authorization")
	if len(a) > 7 && a[:7] == "Bearer " {
		return a[7:]
	}
	if v := r.Header.Get("x-api-key"); v != "" {
		return v
	}
	return r.URL.Query().Get("api_key")
}

func randomToken() (string, error) {
	b := make([]byte, 24)
	// 注意：不能用 os.ReadFile("/dev/urandom") —— 该设备永不 EOF，
	// ReadFile 会无限读取直到内存耗尽被 OOM 杀掉（实测踩过）。
	if _, err := cryptorand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("hub-admin-%x", b[:16]), nil
}

func trimNL(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == ' ') {
		s = s[:len(s)-1]
	}
	return s
}

func logMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t := time.Now()
		next.ServeHTTP(w, r)
		// 只记录网关请求，不记录静态资源
		if len(r.URL.Path) > 4 && r.URL.Path[:4] == "/v1/" {
			log.Printf("%s %s %dB", r.Method, r.URL.Path, time.Since(t).Milliseconds())
		}
	})
}
