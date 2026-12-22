package admin

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/chinaantonyfeng/dsh-apihub/internal/store"
)

// Server 管理面（REST API）。
type Server struct {
	S   *store.Store
	Box interface {
		Encrypt(string) (string, error)
		Decrypt(string) (string, error)
	}
	AdminTok string
}

func (a *Server) Routes(mux *http.ServeMux) {
	// 登录/鉴权中间件包住的 API
	mux.HandleFunc("/admin/api/channels", a.guard(a.channels))
	mux.HandleFunc("/admin/api/channel", a.guard(a.channel))
	mux.HandleFunc("/admin/api/models", a.guard(a.models))
	mux.HandleFunc("/admin/api/model", a.guard(a.model))
	mux.HandleFunc("/admin/api/agents", a.guard(a.agents))
	mux.HandleFunc("/admin/api/agent", a.guard(a.agent))
	mux.HandleFunc("/admin/api/acl", a.guard(a.acl))
	mux.HandleFunc("/admin/api/tokens", a.guard(a.tokens))
	mux.HandleFunc("/admin/api/token", a.guard(a.token))
	mux.HandleFunc("/admin/api/usage", a.guard(a.usage))
	mux.HandleFunc("/admin/api/overview", a.guard(a.overview))
	mux.HandleFunc("/admin/api/login", a.login)
	mux.HandleFunc("/admin/api/logout", a.logout)
	mux.HandleFunc("/admin/api/whoami", a.whoami)
	mux.HandleFunc("/admin/api/password", a.guard(a.setPassword))
}

// guard 校验管理令牌（Bearer 或 cookie）。
func (a *Server) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.authorized(r) {
			writeErr(w, 401, "未登录或令牌错误，请先在页面填入管理令牌")
			return
		}
		next(w, r)
	}
}

func (a *Server) authorized(r *http.Request) bool {
	// ① 账号登录会话（主路径）
	if c, err := r.Cookie("hub_sess"); err == nil && c.Value != "" {
		if _, ok := a.S.ValidSession(c.Value); ok {
			return true
		}
	}
	// ② 管理令牌（运维后门：curl / 脚本用）
	tok := ""
	if h := r.Header.Get("Authorization"); h != "" {
		tok = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if tok == "" {
		tok = r.Header.Get("X-Admin-Token")
	}
	if tok == "" {
		if c, err := r.Cookie("hub_admin"); err == nil {
			tok = c.Value
		}
	}
	if tok == "" || a.AdminTok == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(a.AdminTok)) == 1
}

// login 账号登录：{username, password} → 发会话 cookie。
func (a *Server) login(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Token    string `json:"token"` // 兼容旧前端：直接给管理令牌
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}

	// 兼容：只给了管理令牌 → 视为运维登录
	if in.Username == "" && in.Token != "" {
		if a.AdminTok == "" || subtle.ConstantTimeCompare([]byte(in.Token), []byte(a.AdminTok)) != 1 {
			writeErr(w, 401, "登录失败")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "hub_admin", Value: in.Token, Path: "/",
			HttpOnly: true, SameSite: http.SameSiteLaxMode})
		writeJSON(w, 200, map[string]any{"ok": true, "via": "admin_token"})
		return
	}

	user := strings.TrimSpace(in.Username)
	if user == "" || in.Password == "" {
		writeErr(w, 400, "用户名和密码都要填")
		return
	}
	if !a.S.CheckUser(user, in.Password) {
		writeErr(w, 401, "用户名或密码不对")
		return
	}
	tok, err := a.S.NewSession(user)
	if err != nil {
		writeErr(w, 500, "建登录会话失败")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "hub_sess", Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 7 * 24 * 3600})
	writeJSON(w, 200, map[string]any{"ok": true, "user": user})
}

// logout 登出：清会话。
func (a *Server) logout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("hub_sess"); err == nil {
		a.S.DropSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: "hub_sess", Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.SetCookie(w, &http.Cookie{Name: "hub_admin", Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	writeJSON(w, 200, map[string]any{"ok": true})
}

// whoami 当前登录身份（前端启动时用它判断是否需要登录页）。
func (a *Server) whoami(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("hub_sess"); err == nil {
		if user, ok := a.S.ValidSession(c.Value); ok {
			writeJSON(w, 200, map[string]any{"logged_in": true, "user": user})
			return
		}
	}
	if a.authorized(r) {
		writeJSON(w, 200, map[string]any{"logged_in": true, "user": "admin-token"})
		return
	}
	writeJSON(w, 200, map[string]any{"logged_in": false})
}

// setPassword 改密码（登录后可用）。
func (a *Server) setPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "只支持 POST")
		return
	}
	var in struct {
		Username string `json:"username"`
		OldPass  string `json:"old_password"`
		NewPass  string `json:"new_password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	if strings.TrimSpace(in.NewPass) == "" || len(in.NewPass) < 4 {
		writeErr(w, 400, "新密码至少 4 位")
		return
	}
	if !a.S.CheckUser(in.Username, in.OldPass) {
		writeErr(w, 401, "原密码不对")
		return
	}
	if err := a.S.SetPassword(in.Username, in.NewPass); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.S.DropAllSessions(in.Username) // 旧登录全部失效
	writeJSON(w, 200, map[string]any{"ok": true, "note": "密码已改，请重新登录"})
}

// ---------- 渠道 ----------

func (a *Server) channels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cs, err := a.S.ListChannels()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		// 附带 key 指纹（解密后取前6后4，用于人工分辨是哪把 key）
		for i := range cs {
			if cs[i].APIKeyEnc != "" {
				if k, e := a.Box.Decrypt(cs[i].APIKeyEnc); e == nil && len(k) > 12 {
					cs[i].KeyFP = k[:6] + "…" + k[len(k)-4:]
				}
			}
		}
		// 附带模型清单
		ms, _ := a.S.ListModels(false)
		for i := range cs {
			for _, m := range ms {
				if m.ChannelID == cs[i].ID {
					cs[i].Models = append(cs[i].Models, m)
				}
			}
		}
		writeJSON(w, 200, cs)
	case http.MethodDelete:
		id := qi(r, "id")
		if err := a.S.DeleteChannel(id); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "不支持的方法")
	}
}

func (a *Server) channel(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID       int64  `json:"id"`
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
		BaseURL  string `json:"base_url"`
		APIKey   string `json:"api_key"` // 明文，留空表示不改
		Enabled  *bool  `json:"enabled"`
		Priority int    `json:"priority"`
		Note     string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	proto := store.NormalizeProtocol(in.Protocol)
	if proto == "" {
		writeErr(w, 400, "协议必须是 openai-chat / openai-responses / anthropic / gemini 之一")
		return
	}
	if in.Name == "" || in.BaseURL == "" {
		writeErr(w, 400, "名称与 base_url 必填")
		return
	}
	c := store.Channel{ID: in.ID, Name: in.Name, Protocol: proto, BaseURL: in.BaseURL,
		Enabled: true, Priority: in.Priority, Note: in.Note}
	if in.Enabled != nil {
		c.Enabled = *in.Enabled
	}
	if in.ID > 0 {
		// 保留原 key
		if old, err := a.S.ListChannels(); err == nil {
			for _, oc := range old {
				if oc.ID == in.ID {
					c.APIKeyEnc = oc.APIKeyEnc
					break
				}
			}
		}
	}
	if in.APIKey != "" {
		enc, err := a.Box.Encrypt(in.APIKey)
		if err != nil {
			writeErr(w, 500, "key 加密失败: "+err.Error())
			return
		}
		c.APIKeyEnc = enc
	}
	if err := a.S.SaveChannel(&c); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, c)
}

// ---------- 模型 ----------

func (a *Server) models(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ms, err := a.S.ListModels(true)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, ms)
	case http.MethodDelete:
		if err := a.S.DeleteModel(qi(r, "id")); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "不支持的方法")
	}
}

func (a *Server) model(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID          int64  `json:"id"`
		ChannelID   int64  `json:"channel_id"`
		ModelID     string `json:"model_id"`
		DisplayName string `json:"display_name"`
		ContextLen  int    `json:"context_len"`
		Enabled     *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	if in.ChannelID == 0 || in.ModelID == "" {
		writeErr(w, 400, "channel_id 与 model_id 必填")
		return
	}
	m := store.Model{ID: in.ID, ChannelID: in.ChannelID, ModelID: in.ModelID,
		DisplayName: in.DisplayName, ContextLen: in.ContextLen, Enabled: true}
	if m.DisplayName == "" {
		m.DisplayName = in.ModelID
	}
	if in.Enabled != nil {
		m.Enabled = *in.Enabled
	}
	if err := a.S.SaveModel(&m); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, m)
}

// ---------- 席位 ----------

func (a *Server) agents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		as, err := a.S.ListAgents()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, as)
	case http.MethodDelete:
		if err := a.S.DeleteAgent(qi(r, "id")); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "不支持的方法")
	}
}

func (a *Server) agent(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      int64  `json:"id"`
		Name    string `json:"name"`
		Note    string `json:"note"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeErr(w, 400, "请求体不合法")
		return
	}
	if in.Name == "" {
		writeErr(w, 400, "名称必填")
		return
	}
	ag := store.Agent{ID: in.ID, Name: in.Name, Note: in.Note, Enabled: true}
	if in.Enabled != nil {
		ag.Enabled = *in.Enabled
	}
	if err := a.S.SaveAgent(&ag); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, ag)
}

// ---------- ACL ----------

func (a *Server) acl(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		m, err := a.S.ListACL()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, m)
	case http.MethodPost:
		var in struct {
			AgentID        int64   `json:"agent_id"`
			ModelIDs       []int64 `json:"model_ids"`
			DefaultModelID int64   `json:"default_model_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeErr(w, 400, "请求体不合法")
			return
		}
		if in.AgentID == 0 {
			writeErr(w, 400, "agent_id 必填")
			return
		}
		if err := a.S.SetACL(in.AgentID, in.ModelIDs, in.DefaultModelID); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "count": len(in.ModelIDs)})
	default:
		writeErr(w, 405, "不支持的方法")
	}
}

// ---------- 令牌 ----------

func (a *Server) tokens(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ts, err := a.S.ListTokens()
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, ts)
	case http.MethodPost:
		aid := qi(r, "agent_id")
		if aid == 0 {
			writeErr(w, 400, "agent_id 必填")
			return
		}
		plain, err := a.S.NewToken(aid)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"token": plain, "note": "令牌只显示这一次，请立刻复制保存"})
	case http.MethodDelete:
		if err := a.S.RevokeToken(qi(r, "id")); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	default:
		writeErr(w, 405, "不支持的方法")
	}
}

func (a *Server) token(w http.ResponseWriter, r *http.Request) {
	writeErr(w, 405, "请用 /admin/api/tokens")
}

// ---------- 用量 / 总览 ----------

func (a *Server) usage(w http.ResponseWriter, r *http.Request) {
	st, err := a.S.UsageStats(50)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	rc, err := a.S.UsageRecent(100)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"stats": st, "recent": rc})
}

func (a *Server) overview(w http.ResponseWriter, r *http.Request) {
	cs, _ := a.S.ListChannels()
	ms, _ := a.S.ListModels(false)
	as, _ := a.S.ListAgents()
	ts, _ := a.S.ListTokens()
	var chOn, mOn, aOn, tOn int
	for _, c := range cs {
		if c.Enabled {
			chOn++
		}
	}
	for _, m := range ms {
		if m.Enabled {
			mOn++
		}
	}
	for _, x := range as {
		if x.Enabled {
			aOn++
		}
	}
	for _, t := range ts {
		if t.Enabled {
			tOn++
		}
	}
	writeJSON(w, 200, map[string]any{
		"channels": len(cs), "channels_on": chOn,
		"models": len(ms), "models_on": mOn,
		"agents": len(as), "agents_on": aOn,
		"tokens": len(ts), "tokens_on": tOn,
	})
}

// ---------- 工具 ----------

func qi(r *http.Request, key string) int64 {
	v, _ := strconv.ParseInt(r.URL.Query().Get(key), 10, 64)
	return v
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": msg})
}

var _ = fmt.Sprintf
