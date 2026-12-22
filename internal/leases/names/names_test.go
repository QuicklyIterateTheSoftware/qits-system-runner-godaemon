package names

import "testing"

func TestNamesAreDerivedAndReadBack(t *testing.T) {
	n := New("r1234567890")
	c, err := n.Container("l-1")
	if err != nil || c != "qits-system-runner-lease-l-1-r1234567" {
		t.Fatalf("%q %v", c, err)
	}
	if _, err := n.Container("L1"); err == nil || err.Error() != "lease id 'L1' cannot be part of a name ([a-z0-9][a-z0-9-]{0,99})" {
		t.Fatalf("%v", err)
	}
	if id, ok := n.LeaseOf(c); !ok || id != "l-1" {
		t.Fatalf("%q %v", id, ok)
	}
	if _, ok := n.LeaseOf("qits-system-runner-lease-l-1-other123"); ok {
		t.Fatal("another target's")
	}
	w, _ := n.WorkVolume("rel-qsysd-rr-1")
	g, _ := n.WorkGitVolume("rel-qsysd-rr-1")
	if w != "qits-system-runner-work-rel-qsysd-rr-1-r1234567" || g != "qits-system-runner-work-rel-qsysd-rr-1-git-r1234567" {
		t.Fatal(w, g)
	}
	if !n.IsWorkVolume(w) || n.IsWorkVolume(g) {
		t.Fatal("a git volume is no work volume")
	}
	if k, ok := n.WorkKeyOf(w); !ok || k != "rel-qsysd-rr-1" {
		t.Fatal(k)
	}
	if n.LoginProbe() != "qits-system-runner-login-probe-r1234567" {
		t.Fatal(n.LoginProbe())
	}
	if s, _ := n.SignIn("claude"); s != "qits-system-runner-sign-in-claude-r1234567" {
		t.Fatal(s)
	}
}

func TestWorkAliasAndBrief(t *testing.T) {
	k := "rel-a1"
	if WorkAlias(&k) != "/work/rel-a1" || WorkAlias(nil) != "" {
		t.Fatal(WorkAlias(&k))
	}
	ws := "ws-1"
	if WorkAlias(&ws) != "" {
		t.Fatal("not a release key")
	}
	long := make([]byte, 500)
	for i := range long {
		long[i] = 'a'
	}
	if b := Brief(string(long)); len([]rune(b)) != 401 {
		t.Fatal(len(b))
	}
	if !Absent("Error: No such container: x") || !Absent("volume abc not found") || Absent("image not found") {
		t.Fatal("absent")
	}
}
