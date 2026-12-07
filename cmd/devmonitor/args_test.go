package main

import "testing"

func TestParseArgs(t *testing.T) {
	a := parseArgs([]string{"send", "--from", "me@x", "bob@y", "hello", "--peek", "--port=1", "world", "--all-projects"},
		[]string{"from", "port"}, []string{"peek"}, []string{"all-projects"})
	if len(a.errors) != 0 || a.str("from") != "me@x" || a.str("port") != "1" || !a.bools["peek"] || !a.has("all-projects") {
		t.Fatalf("%+v", a)
	}
	if got := a.pos; len(got) != 4 || got[1] != "bob@y" || got[3] != "world" {
		t.Fatalf("pos %v", got)
	}
	if b := parseArgs([]string{"--nope"}, nil, nil, nil); len(b.errors) != 1 {
		t.Fatal("unknown option accepted")
	}
}
