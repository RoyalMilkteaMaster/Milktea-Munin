package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"milktea-munin/memory"
	"milktea-munin/tests/hosttrap"
)

// 使用者輸入的文件、目錄與遠端名稱含隔離對象的識別時，錯誤不說出識別，不論識別或路徑裡有哪些標點。
func TestEnteredPathsDoNotNameIsolatedProjects(t *testing.T) {
	const id = "p-00000000000000bb"
	d := newDevice(t, "agents-memory")
	project := newProject(t, filepath.Join(d.home, "甲"), "甲")
	munin(t, exitOK, "project-update", "--dir", project, "--summary", "合成")
	memoryAccess(t, exitOK, "--limit", "project:"+id+"=isolated", "--limit", "project:alpha，beta=isolated", "--limit", "project:alpha（team）=isolated", "--limit", "project:my team=isolated")
	t.Chdir(project)
	secret := []string{id, "00000000", "000000bb", "alpha", "beta", "team"}

	for _, document := range []string{
		"topics/alpha，beta.md", "topics/alpha（team）.md", "Zmy team/x.md", id + "：說明.md", id + " notes，草稿/x.md", "topics/p-00000000（000000bb）.md", id,
	} {
		code, out := call("project-update", "--doc", document)
		if code != exitUsage {
			t.Errorf("%s：結束碼 %d\n%s", document, code, out)
		}
		wantContains(t, out, "請提供相對於專案根目錄的路徑：記憶庫以外的位置")
		wantMissing(t, out, secret...)
	}
	_, out := call("project-update", "--doc", "docs/沒有.md")
	wantContains(t, out, "路徑：docs/沒有.md") // 無關的路徑照常顯示

	for _, name := range []string{id + "：說明", "p-00000000（000000bb）", "alpha，beta"} {
		path := filepath.Join(d.home, name)
		for kind, want := range map[string]string{"不存在": "記憶庫以外的位置", "一般檔案": "記憶庫以外的位置 不是目錄", "讀不到 Git 資料": "無法讀取 記憶庫以外的位置 的 Git 資料"} {
			os.RemoveAll(path)
			switch kind {
			case "一般檔案":
				write(t, path, "合成\n")
			case "讀不到 Git 資料":
				write(t, filepath.Join(path, ".git"), "損壞\n")
			}
			for _, command := range []string{"project-show", "project-update"} {
				code, out := call(command, "--dir", path)
				if code == exitOK {
					t.Errorf("%s %s %s：應失敗\n%s", command, name, kind, out)
				}
				wantContains(t, out, want)
				wantMissing(t, out, secret...)
			}
		}
		os.RemoveAll(path)
	}

	// 還不能確定而請使用者決定時也相同。
	unclear := filepath.Join(d.home, "p-00000000（000000bb）", "甲") // 與已登記的專案同名
	gitIn(t, newProject(t, unclear, "甲"), "init", "-q")
	source := filepath.Join(d.home, "p-00000000（000000bb）.md")
	write(t, source, "合成\n")
	hosttrap.SkipOnWindows(t, "使用中的目錄不能移除")
	t.Chdir(d.home)
	if err := os.RemoveAll(project); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"project-show", "--dir", unclear}, {"project-update", "--dir", unclear}, {"memory-import-source", "--allow", "document", "--path", source}} {
		code, out := call(args...)
		if code != exitNeedsConfirm {
			t.Errorf("%v：結束碼 %d", args, code)
		}
		wantContains(t, out, "記憶庫以外的位置")
		wantMissing(t, out, secret...)
	}
}

// 手動寫進設定的隨拋工作目錄不是絕對路徑時，錯誤同樣不說出隔離對象的識別。無關的值照常顯示，方便更正。
func TestHandWrittenEphemeralDirDoesNotNameIsolatedProjects(t *testing.T) {
	const id = "p-00000000000000bb"
	d := newDevice(t, "agents-memory")
	project := newProject(t, filepath.Join(d.home, "甲"), "甲")
	memoryAccess(t, exitOK, "--limit", "project:"+id+"=isolated")
	for dir, want := range map[string]string{id + "：夾": "記憶庫以外的位置", "p-00000000（000000bb）": "記憶庫以外的位置", "相對夾": "相對夾"} {
		if err := memory.UpdateConfig(filepath.Join(d.home, ".munin"), func(config map[string]json.RawMessage) (err error) {
			config["ephemeral_dirs"], err = json.Marshal([]string{dir})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"memory-read", "--project", "none"}, {"project-show", "--dir", project}, {"memory-access", "--list"}} {
			code, out := call(args...)
			if code == exitOK {
				t.Errorf("%v：應失敗\n%s", args, out)
			}
			wantContains(t, out, `隨拋工作目錄 "`+want+`" 須為絕對路徑`)
			wantMissing(t, out, id, "00000000", "000000bb")
		}
	}
}

// 同步的確認訊息引用遠端名稱，識別含標點時同樣不顯示。
func TestRemoteNamesDoNotNameIsolatedProjects(t *testing.T) {
	d := newDevice(t, "agents-memory")
	memoryAccess(t, exitOK, "--limit", "project:alpha，beta=isolated", "--limit", "project:alpha（team）=isolated")
	syncNow(t, exitOK, "--project", "none") // 先建立本機 Git
	for _, name := range []string{"topics/alpha，beta", "topics/alpha（team）"} {
		d.git(t, "remote", "add", name, filepath.Join(d.home, "一"))
		d.git(t, "remote", "set-url", "--add", name, filepath.Join(d.home, "二"))
		out := syncNow(t, exitNeedsConfirm, "--project", "none", "--remote", name)
		wantContains(t, out, "遠端 記憶庫內的檔案", "Munin 只使用一個")
		wantMissing(t, out, "alpha", "beta", "team")
		d.git(t, "remote", "remove", name)
	}
}

// 尚未交付的一批由下次喚醒重新核對，狀態不顯示正常間隔算出的時間。已交付的維持原本的時間。
func TestKeeperStatusShowsUndeliveredWork(t *testing.T) {
	f := newKeeperFixture(t, "tool-inventory")
	requested := time.Date(2026, 1, 15, 8, 30, 0, 0, time.UTC)
	stamp := requested.Format(time.RFC3339)
	next := "下次 " + requested.Add(time.Hour).Local().Format("2006-01-02 15:04") // 狀態以本地時間顯示
	for undelivered, want := range map[string][]string{
		"true":  {"待 AI 判斷，每 1h，下次 喚醒時\n", "尚未交付，由下次喚醒重新核對"},
		"false": {"待 AI 判斷，每 1h，" + next + "\n", "已請求 AI 但尚未回報完成"},
	} {
		write(t, filepath.Join(f.home, ".munin", "keeper", "state.json"),
			`{"last_wake": "`+stamp+`", "tasks": {"tool-inventory": {"result": "needs-ai", "ai_requested": "`+stamp+`", "undelivered": `+undelivered+`}}}`)
		code, out := call("keeper-status")
		if code != exitOK {
			t.Errorf("結束碼 %d", code)
		}
		wantContains(t, out, want...)
		if undelivered == "true" {
			wantMissing(t, out, "下次 2026", "已請求 AI 但尚未回報完成")
		} else {
			wantMissing(t, out, "喚醒時", "尚未交付")
		}
	}
}
