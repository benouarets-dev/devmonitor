package pyval

import (
	"reflect"
	"testing"
)

func TestPaths(t *testing.T) {
	cases := map[string]string{"/a//b/./c/": "/a/b/c", "": ".", "a/../b": "a/../b", "/": "/", "./x": "x"}
	for in, want := range cases {
		if got := CleanPath(in); got != want {
			t.Errorf("CleanPath(%q) = %q, want %q", in, got, want)
		}
	}
	if got := PathParents("/a/b"); !reflect.DeepEqual(got, []string{"/a/b", "/a", "/"}) {
		t.Fatal(got)
	}
	if got := PathParents("a/b"); !reflect.DeepEqual(got, []string{"a/b", "a", "."}) {
		t.Fatal(got)
	}
	if PathName("/") != "" || PathName("/a/b.c") != "b.c" {
		t.Fatal("PathName")
	}
	if WithoutSuffix("/x/s.jsonl") != "/x/s" || WithoutSuffix("/x/.hidden") != "/x/.hidden" || WithoutSuffix("/x/a.b.c") != "/x/a.b" {
		t.Fatal("WithoutSuffix")
	}
}

func TestStrings(t *testing.T) {
	if got := SplitLines("a\r\nb\rc\n\nd e\n"); !reflect.DeepEqual(got, []string{"a", "b", "c", "", "d", "e"}) {
		t.Fatal(got)
	}
	if got := Fields(" a\x1cb c "); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
		t.Fatal(got)
	}
	if Cut("héllo", 2) != "hé" || RuneLen("hé") != 2 {
		t.Fatal("Cut")
	}
	if Str(7.0) != "7.0" || Str(int64(7)) != "7" || Str(true) != "True" || StrOr(nil) != "" || Repr("x") != "'x'" {
		t.Fatal("Str")
	}
	if Truthy(map[string]any{}) || !Truthy([]any{1}) || Or(nil, "", "b") != "b" || Or(nil, "") != "" {
		t.Fatal("Truthy/Or")
	}
	if Int("12") != 12 || Int(3.9) != 3 || !Equal(int64(3), 3.0) {
		t.Fatal("Int/Equal")
	}
}
