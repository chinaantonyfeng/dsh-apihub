package store

import (
	"path/filepath"
	"testing"
)

func TestSetACLPreservesDefaultWhenOmitted(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ch := &Channel{Name: "c", Protocol: "openai-chat", BaseURL: "http://127.0.0.1:1/v1", Enabled: true, Priority: 1}
	if err := st.SaveChannel(ch); err != nil {
		t.Fatal(err)
	}
	m1 := &Model{ChannelID: ch.ID, ModelID: "m1", DisplayName: "M1", Enabled: true}
	m2 := &Model{ChannelID: ch.ID, ModelID: "m2", DisplayName: "M2", Enabled: true}
	if err := st.SaveModel(m1); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveModel(m2); err != nil {
		t.Fatal(err)
	}
	ag := &Agent{Name: "seat", Enabled: true}
	if err := st.SaveAgent(ag); err != nil {
		t.Fatal(err)
	}
	if err := st.SetACL(ag.ID, []int64{m1.ID, m2.ID}, m2.ID); err != nil {
		t.Fatal(err)
	}
	if id, ok := st.DefaultModelFor(ag.ID); !ok || id != m2.ID {
		t.Fatalf("default after first set = %d,%v want %d", id, ok, m2.ID)
	}
	// UI 常见：只发 model_ids，不带 default_model_id(0) → 应保留旧默认 m2
	if err := st.SetACL(ag.ID, []int64{m1.ID, m2.ID}, 0); err != nil {
		t.Fatal(err)
	}
	if id, ok := st.DefaultModelFor(ag.ID); !ok || id != m2.ID {
		t.Fatalf("default after omitted = %d,%v want %d", id, ok, m2.ID)
	}
	// 旧默认被移出新名单 → 回落新名单第一项
	if err := st.SetACL(ag.ID, []int64{m1.ID}, 0); err != nil {
		t.Fatal(err)
	}
	if id, ok := st.DefaultModelFor(ag.ID); !ok || id != m1.ID {
		t.Fatalf("default after removing old default = %d,%v want %d", id, ok, m1.ID)
	}
	if name, ok := st.DefaultModelName(ag.ID); !ok || name != "M1" {
		t.Fatalf("DefaultModelName = %q,%v", name, ok)
	}
	// 显式默认优先
	if err := st.SetACL(ag.ID, []int64{m1.ID, m2.ID}, m2.ID); err != nil {
		t.Fatal(err)
	}
	if name, ok := st.DefaultModelName(ag.ID); !ok || name != "M2" {
		t.Fatalf("DefaultModelName explicit = %q,%v", name, ok)
	}
}
