package main

import "testing"

func TestParseRange(t *testing.T) {
	const size = int64(1000)
	cases := []struct {
		h     string
		start int64
		end   int64
		ok    bool
	}{
		{"bytes=0-99", 0, 99, true},
		{"bytes=100-", 100, 999, true},
		{"bytes=-50", 950, 999, true},
		{"bytes=-1000", 0, 999, true},  // 后缀超过长度 → 全段
		{"bytes=-0", 0, 0, false},      // 语法上无意义
		{"bytes=999-1000", 999, 999, true},
		{"bytes=1000-", 0, 0, false},   // 起点越界
		{"bytes=50-10", 0, 0, false},   // 反向
		{"bytes=0-1,5-6", 0, 0, false}, // 多段不支持：宁可整段
		{"items=0-1", 0, 0, false},
		{"bytes=abc-", 0, 0, false},
		{"", 0, 0, false},
		{"bytes=0-", 0, 999, true},
	}
	for _, c := range cases {
		s, e, ok := parseRange(c.h, size)
		if ok != c.ok || (ok && (s != c.start || e != c.end)) {
			t.Fatalf("parseRange(%q)=%d,%d,%v want %d,%d,%v", c.h, s, e, ok, c.start, c.end, c.ok)
		}
	}
	// 0 字节文件不接受任何 Range，由调用方走整段 GET
	if _, _, ok := parseRange("bytes=0-0", 0); ok {
		t.Fatal("size=0 时不应接受 Range")
	}
}

func TestHrefEscaping(t *testing.T) {
	cases := map[string]string{
		"/a.txt":        "/a.txt",
		"/目录/a b.txt": "/%E7%9B%AE%E5%BD%95/a%20b.txt",
		"/x#y.txt":      "/x%23y.txt",
		"/q?.txt":       "/q%3F.txt",
	}
	for in, want := range cases {
		if got := hrefOf(in, false); got != want {
			t.Fatalf("hrefOf(%q)=%q want %q", in, got, want)
		}
	}
	if got := hrefOf("/dir", true); got != "/dir/" {
		t.Fatalf("目录应以斜杠结尾，得到 %q", got)
	}
	if got := hrefOf("/", true); got != "/" {
		t.Fatalf("根应为 /，得到 %q", got)
	}
}

func TestApfsPathTraversal(t *testing.T) {
	bad := []string{"/a/../b", "/..", "/x/%2e%2e/y"}
	for _, p := range bad {
		if got := apfsPathOf(p); got != "" {
			t.Fatalf("穿越路径 %q 应被拒，得到 %q", p, got)
		}
	}
	if got := apfsPathOf("/a//b"); got != "/a/b" {
		t.Fatalf("重复斜杠应合并，得到 %q", got)
	}
	if got := apfsPathOf(""); got != "/" {
		t.Fatalf("空路径应为根，得到 %q", got)
	}
}
