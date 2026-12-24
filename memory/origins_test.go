package memory

import "testing"

// 限制的傳遞不需要 Git，也能用於本機的讀取與保存。
func TestOriginsNeedNoRepository(t *testing.T) {
	access := &Access{settings: AccessSettings{Limits: map[string]Level{"project:p-00000000000000aa": Isolated, "ai:codex": ReadOnly}}}
	entries := []Entry{
		{ID: "m-a", Scope: []string{"project:p-00000000000000aa"}, raw: "topics/a.md"},
		{ID: "m-b", Scope: []string{"global"}, Sources: []string{"memory:m-a", "memory:m-c"}, raw: "topics/b.md"},
		{ID: "m-c", Scope: []string{"global"}, Sources: []string{"file:topics/./b.md#一/../二"}, raw: "topics/c.md"}, // 與 m-b 互相引用
		{ID: "m-d", Scope: []string{"global"}, Sources: []string{"codex:s-1"}, raw: "topics/d.md"},
		{ID: "m-e", Scope: []string{"global"}, Sources: []string{"memory:m-d"}, raw: "topics/e.md"},
		{ID: "m-f", Scope: []string{"global"}, Sources: []string{"memory:m-aa", "file:old-topics/a.md"}, raw: "topics/f.md"}, // 只是名稱相近
	}
	for op, want := range map[Operation]map[string]limit{
		Read:  {"m-a": forbidden, "m-b": forbidden, "m-c": forbidden},
		Write: {"m-a": forbidden, "m-b": forbidden, "m-c": forbidden, "m-d": forbidden, "m-e": forbidden},
	} {
		var seen []origin
		for _, e := range entries {
			seen = append(seen, origin{path: e.raw, id: e.ID, sources: e.Sources, owners: access.owners(op, e)})
		}
		found := traceOrigins(seen)
		for i, e := range entries {
			if got := max(seen[i].own(), found.of(e.Sources)); got != want[e.ID] {
				t.Errorf("操作 %v 的 %s：%v，應為 %v", op, e.ID, got, want[e.ID])
			}
		}
	}
}
