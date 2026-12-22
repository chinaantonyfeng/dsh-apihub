package store

import (
	"database/sql"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Store 封装 SQLite。
type Store struct {
	db *sql.DB
}

// Open 打开并迁移数据库。
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// DB 暴露底层连接供管理面使用。
func (s *Store) DB() *sql.DB { return s.db }

const schema = `
CREATE TABLE IF NOT EXISTS channels (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  name        TEXT NOT NULL,
  protocol    TEXT NOT NULL,           -- openai-chat | openai-responses | anthropic | gemini
  base_url    TEXT NOT NULL,
  api_key_enc TEXT NOT NULL DEFAULT '',
  enabled     INTEGER NOT NULL DEFAULT 1,
  priority    INTEGER NOT NULL DEFAULT 100,
  note        TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS models (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  channel_id  INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  model_id    TEXT NOT NULL,           -- 上游真实模型名
  display_name TEXT NOT NULL DEFAULT '',
  context_len INTEGER NOT NULL DEFAULT 0,
  enabled     INTEGER NOT NULL DEFAULT 1,
  UNIQUE(channel_id, model_id)
);
CREATE TABLE IF NOT EXISTS agents (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  name       TEXT NOT NULL UNIQUE,
  note       TEXT NOT NULL DEFAULT '',
  enabled    INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS agent_models (
  agent_id  INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  model_id  INTEGER NOT NULL REFERENCES models(id) ON DELETE CASCADE,
  is_default INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(agent_id, model_id)
);
CREATE TABLE IF NOT EXISTS tokens (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  agent_id   INTEGER NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  token_hash TEXT NOT NULL UNIQUE,
  token_tail TEXT NOT NULL,             -- 后 8 位，供展示
  enabled    INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL,
  revoked_at TEXT
);
CREATE TABLE IF NOT EXISTS usage (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  ts           TEXT NOT NULL,
  agent_id     INTEGER NOT NULL DEFAULT 0,
  model_name   TEXT NOT NULL DEFAULT '',
  channel_id   INTEGER NOT NULL DEFAULT 0,
  prompt_tk    INTEGER NOT NULL DEFAULT 0,
  completion_tk INTEGER NOT NULL DEFAULT 0,
  latency_ms   INTEGER NOT NULL DEFAULT 0,
  status       INTEGER NOT NULL DEFAULT 0,
  err_msg      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_usage_ts ON usage(ts);
CREATE TABLE IF NOT EXISTS settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS chats (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  agent      TEXT NOT NULL,            -- 席位名（与 agents.name 一致）
  role       TEXT NOT NULL,            -- user | ai
  content    TEXT NOT NULL,
  model      TEXT NOT NULL DEFAULT '',
  status     TEXT NOT NULL DEFAULT '', -- ok | error | running
  meta       TEXT NOT NULL DEFAULT '', -- JSON：词元/耗时/权限档等
  created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chats_agent ON chats(agent, id);
CREATE TABLE IF NOT EXISTS cli_sessions (
  agent      TEXT PRIMARY KEY,
  session_id TEXT NOT NULL DEFAULT '', -- 各 CLI 的会话续接 id
  updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS users (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  username   TEXT NOT NULL UNIQUE,
  pass_hash  TEXT NOT NULL,             -- PBKDF2 式迭代 SHA256，不存明文
  salt       TEXT NOT NULL,
  enabled    INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
  token      TEXT PRIMARY KEY,          -- 登录后发的随机令牌（cookie 里放它）
  username   TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  created_at TEXT NOT NULL
);
`

func (s *Store) migrate() error {
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("建表失败: %w", err)
	}
	return nil
}

// Now 统一时间字符串。
func Now() string { return time.Now().Format("2006-01-02 15:04:05") }
