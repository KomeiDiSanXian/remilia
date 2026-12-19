package configcheck

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestFindListenCollisionsNormalizationMatrix 覆盖监听地址规范化与重叠矩阵：
// 同端口同地址/别名/通配地址必须冲突；不同端口、不同具体主机与临时端口 0 不冲突。
func TestFindListenCollisionsNormalizationMatrix(t *testing.T) {
	cases := []struct {
		name      string
		a, b      string
		collision bool
	}{
		{"same exact", "127.0.0.1:8080", "127.0.0.1:8080", true},
		{"trim spaces and leading zero port", " 127.0.0.1:08080 ", "127.0.0.1:8080", true},
		{"case insensitive host", "LOCALHOST:8080", "localhost:8080", true},
		{"localhost ipv4 alias", "localhost:8080", "127.0.0.1:8080", true},
		{"localhost ipv6 alias", "localhost:8080", "[::1]:8080", true},
		{"ipv6 canonical", "[0:0:0:0:0:0:0:1]:8080", "[::1]:8080", true},
		{"wildcard ipv4 overlaps specific", "0.0.0.0:8080", "127.0.0.1:8080", true},
		{"empty host wildcard overlaps specific", ":8080", "127.0.0.1:8080", true},
		{"ipv6 wildcard overlaps ipv4", "[::]:8080", "127.0.0.1:8080", true},
		{"wildcard overlaps wildcard", "0.0.0.0:8080", "[::]:8080", true},
		{"different port", "127.0.0.1:8080", "127.0.0.1:8081", false},
		{"different loopback host", "127.0.0.1:8080", "127.0.0.2:8080", false},
		{"different ipv4 loopback and ipv6 loopback", "127.0.0.1:8080", "[::1]:8080", false},
		{"different hostname", "app-a.internal:8080", "app-b.internal:8080", false},
		{"ephemeral port zero same", "127.0.0.1:0", "127.0.0.1:0", false},
		{"ephemeral port zero wildcard", ":0", "0.0.0.0:0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FindListenCollisions([]Listener{
				{Owner: "a", Address: tc.a},
				{Owner: "b", Address: tc.b},
			})
			if tc.collision && len(got) != 1 {
				t.Fatalf("collisions = %+v, want 1 for %q vs %q", got, tc.a, tc.b)
			}
			if !tc.collision && len(got) != 0 {
				t.Fatalf("collisions = %+v, want none for %q vs %q", got, tc.a, tc.b)
			}
			if tc.collision {
				if got[0].First.Owner != "a" || got[0].Second.Owner != "b" || got[0].Port != 8080 {
					t.Fatalf("collision metadata = %+v", got[0])
				}
			}
		})
	}

	// 三个监听同时冲突时按输入顺序确定性输出所有对；空地址/无效地址忽略。
	got := FindListenCollisions([]Listener{
		{Owner: "one", Address: "127.0.0.1:9000"},
		{Owner: "empty", Address: "  "},
		{Owner: "bad", Address: "not-an-address"},
		{Owner: "two", Address: "0.0.0.0:9000"},
		{Owner: "three", Address: ":9000"},
	})
	if len(got) != 3 {
		t.Fatalf("three-way collisions = %+v, want 3 pairs", got)
	}
	if got[0].First.Owner != "one" || got[0].Second.Owner != "two" ||
		got[1].First.Owner != "one" || got[1].Second.Owner != "three" ||
		got[2].First.Owner != "two" || got[2].Second.Owner != "three" {
		t.Fatalf("collision order = %+v, want deterministic input order", got)
	}
}

// TestFindDirCollisionsNormalizationMatrix 覆盖目录路径规范化/重叠：
// 相同、嵌套、尾斜杠、点段、相对/绝对、Windows 盘符与 UNC、大小写语义。
func TestFindDirCollisionsNormalizationMatrix(t *testing.T) {
	root := t.TempDir()
	abs := func(parts ...string) string {
		return filepath.Join(append([]string{root}, parts...)...)
	}
	cases := []struct {
		name      string
		a, b      string
		collision bool
		relation  string
	}{
		{"same", abs("spool"), abs("spool"), true, "same"},
		{"trailing slash", abs("spool") + string(filepath.Separator), abs("spool"), true, "same"},
		{"dotdot and dot segments", abs("a", "b", "..", "spool"), abs("a", "spool"), true, "same"},
		{"nested child", abs("data"), abs("data", "spool"), true, "nested"},
		{"nested parent reverse", abs("data", "spool"), abs("data"), true, "nested"},
		{"sibling prefix not nested", abs("data", "spool"), abs("data", "spool-other"), false, ""},
		{"different path", abs("state"), abs("spool"), false, ""},
		{"windows drive case insensitive", `C:\Data\Account\Spool\`, `c:/data/account/spool`, true, "same"},
		{"windows drive nested", `C:\Data\Account`, `C:\Data\Account\spool`, true, "nested"},
		{"windows different drive", `C:\Data\spool`, `D:\Data\spool`, false, ""},
		{"unc case insensitive", `\\Server\Share\Data\spool`, `//server/share/data/spool`, true, "same"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FindDirCollisions([]DirTarget{
				NewDirTarget("a", "spool_dir", tc.a),
				NewDirTarget("b", "outbox_dir", tc.b),
			})
			if tc.collision {
				if len(got) != 1 {
					t.Fatalf("collisions = %+v, want 1 for %q vs %q", got, tc.a, tc.b)
				}
				if got[0].Relation != tc.relation {
					t.Fatalf("relation = %q, want %q", got[0].Relation, tc.relation)
				}
				if got[0].First.Path != strings.TrimSpace(tc.a) || got[0].Second.Path != strings.TrimSpace(tc.b) {
					t.Fatalf("collision lost original paths: %+v", got[0])
				}
			} else if len(got) != 0 {
				t.Fatalf("collisions = %+v, want none for %q vs %q", got, tc.a, tc.b)
			}
		})
	}

	// POSIX 路径在 Linux 上保留大小写敏感；Windows 路径规则与宿主平台无关。
	if got := PathsOverlap("/srv/Remilia/spool", "/srv/remilia/spool"); runtimeCaseInsensitive() {
		if !got {
			t.Fatal("Windows host should treat path case as insensitive")
		}
	} else if got {
		t.Fatal("POSIX path case must remain distinct on non-Windows host")
	}
	// 相对路径按当前工作目录解析：相同相对路径必须冲突，空路径忽略。
	if !PathsOverlap("data/v2/account/spool", "./data/v2/account/spool/") {
		t.Fatal("relative paths resolving to same directory should overlap")
	}
	empty := FindDirCollisions([]DirTarget{
		NewDirTarget("a", "spool_dir", ""),
		NewDirTarget("b", "spool_dir", "   "),
	})
	if len(empty) != 0 {
		t.Fatalf("empty paths should be ignored: %+v", empty)
	}
	// 多目录冲突按输入顺序确定性输出。
	many := FindDirCollisions([]DirTarget{
		NewDirTarget("one", "spool_dir", abs("x")),
		NewDirTarget("two", "outbox_dir", abs("x")),
		NewDirTarget("three", "state_dir", abs("x", "nested")),
	})
	if len(many) != 3 {
		t.Fatalf("three-way collisions = %+v, want 3 pairs", many)
	}
}

func runtimeCaseInsensitive() bool {
	return filepath.Separator == '\\'
}
