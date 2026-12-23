package memory_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"milktea-munin/memory"
)

func wantPreference(t *testing.T, a *memory.Access, value string, layer memory.PreferenceLayer) {
	t.Helper()
	got, from, err := a.Preference("density", "minimal")
	if err != nil || got != value || from != layer {
		t.Errorf("偏好為 %q（%s，%v），預期 %q（%s）", got, from, err, value, layer)
	}
}

func setPreference(t *testing.T, a *memory.Access, layer memory.PreferenceLayer, value string) {
	t.Helper()
	if err := a.SetPreference(layer, "density", value); err != nil {
		t.Fatal(err)
	}
}

func TestPreferencePrecedence(t *testing.T) {
	root, data := library(t)
	inA, inB := open(t, root, work), open(t, root, personal)
	wantPreference(t, inA, "minimal", memory.ProductDefault)
	setPreference(t, inA, memory.GlobalPreference, "balanced")
	wantPreference(t, inA, "balanced", memory.GlobalPreference)
	setPreference(t, inA, memory.LocalPreference, "full")
	wantPreference(t, inA, "full", memory.LocalPreference)
	setPreference(t, inA, memory.ProjectPreference, "minimal")
	wantPreference(t, inA, "minimal", memory.ProjectPreference)
	wantPreference(t, inB, "full", memory.LocalPreference)

	// 清除較局部的值後回到下一層，順序與設定先後無關。
	setPreference(t, inA, memory.ProjectPreference, "")
	wantPreference(t, inA, "full", memory.LocalPreference)
	setPreference(t, inA, memory.LocalPreference, "")
	wantPreference(t, inA, "balanced", memory.GlobalPreference)

	// 另一台設備連接同一份記憶庫時，只帶走全域與專案層。
	setPreference(t, inA, memory.LocalPreference, "full")
	setPreference(t, inB, memory.ProjectPreference, "minimal")
	otherHome := t.TempDir()
	other := filepath.Join(otherHome, ".munin")
	if _, err := memory.Init(memory.InitOptions{Home: otherHome, RuntimeRoot: other, DataRoot: data, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	wantPreference(t, open(t, other, work), "balanced", memory.GlobalPreference)
	wantPreference(t, open(t, other, personal), "minimal", memory.ProjectPreference)
}

func TestPreferencesCannotWidenAccess(t *testing.T) {
	root, _ := library(t)
	a := open(t, root, work)
	for _, key := range []string{"access_limits", "ephemeral_access", "project:p-a", "account:codex/work"} {
		for _, layer := range []memory.PreferenceLayer{memory.ProjectPreference, memory.LocalPreference, memory.GlobalPreference} {
			if err := a.SetPreference(layer, key, "read-write"); err != nil {
				t.Fatal(err)
			}
		}
	}
	configure(t, root, limit("project:p-a", memory.ReadOnly))
	setPreference(t, open(t, root, personal), memory.GlobalPreference, "balanced")

	a = open(t, root, work)
	want(t, a, shared, true, false, false)
	wantPreference(t, a, "balanced", memory.GlobalPreference)
	var restricted *memory.Restricted
	for _, layer := range []memory.PreferenceLayer{memory.ProjectPreference, memory.GlobalPreference} {
		if err := a.SetPreference(layer, "density", "full"); !errors.As(err, &restricted) {
			t.Errorf("唯讀範圍不應改寫記憶庫中的偏好：%v", err)
		}
	}
	chat := personal
	chat.Ephemeral = "1"
	want(t, open(t, root, chat), shared, true, false, false)

	configure(t, root, limit("project:p-a", memory.Isolated))
	wantPreference(t, open(t, root, work), "minimal", memory.ProductDefault)
}

func TestInvalidPreferencesAreNotOverwritten(t *testing.T) {
	root, data := library(t)
	a := open(t, root, work)
	path := filepath.Join(data, "settings.json")
	for _, content := range []string{`{壞掉`, `{"preferences": ["x"]}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.Preference("density", "minimal"); err == nil {
			t.Errorf("應回報無效的設定：%s", content)
		}
		if err := a.SetPreference(memory.GlobalPreference, "density", "full"); err == nil {
			t.Errorf("不應覆寫無效的設定：%s", content)
		}
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Errorf("設定被改寫為 %s", got)
		}
	}

	if err := os.WriteFile(path, []byte(`{"other": 12345678901234567890}`), 0o600); err != nil {
		t.Fatal(err)
	}
	setPreference(t, a, memory.GlobalPreference, "full")
	if got, _ := os.ReadFile(path); !strings.Contains(string(got), "12345678901234567890") {
		t.Errorf("其他設定遺失：%s", got)
	}
	noProject := work
	noProject.Project = memory.None
	if err := open(t, root, noProject).SetPreference(memory.ProjectPreference, "density", "full"); err == nil {
		t.Error("沒有專案時不應保存專案偏好")
	}
	if err := a.SetPreference(memory.ProductDefault, "density", "full"); err == nil {
		t.Error("產品預設不可改寫")
	}
}

func TestLocalPreferenceWithoutLibrary(t *testing.T) {
	a := open(t, filepath.Join(t.TempDir(), ".munin"), work)
	setPreference(t, a, memory.LocalPreference, "full")
	wantPreference(t, a, "full", memory.LocalPreference)
	want(t, a, shared, false, false, false)
	if err := a.SetPreference(memory.GlobalPreference, "density", "full"); err == nil {
		t.Error("尚未接入記憶庫時不應保存全域偏好")
	}
}
