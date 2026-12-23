package volumes

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func (fx *fixture) removes() int {
	n := 0
	for _, r := range fx.execs() {
		if slices.Contains(r, Remove) {
			n++
		}
	}
	return n
}

// qits-4383: from the purge's start the key is not made, and its volume is
// asked after again, also when docker removes it only after its deadline.
func TestAPurgeBegunForgetsTheVolumeAndAsksDockerAgain(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", work, 0, work+"|"+mountpoint+"/"+key+"\n", "")
	_ = fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	if !fx.w.Made(key) {
		t.Fatal("made")
	}
	fx.w.Purging(key)
	if fx.w.Made(key) {
		t.Fatal("no preparer command enters a directory being purged")
	}
	n := len(fx.f.CallsOf("volume"))
	_ = fx.w.Ensure(ctx, fx.d.Driver, key, deadline) // the volume rm did not answer: still there
	if len(fx.f.CallsOf("volume")) == n || !fx.w.Made(key) {
		t.Fatal("not asked")
	}
	n = len(fx.f.CallsOf("volume"))
	_ = fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	if len(fx.f.CallsOf("volume")) == n {
		t.Fatal("asked every time while docker may still remove it")
	}
	fx.absent(work) // docker removed it after all
	fx.f.AnswerFor("volume-inspect", rootVol, 0, mountpoint+"\n", "")
	if why := fx.w.Ensure(ctx, fx.d.Driver, key, deadline); why != "" {
		t.Fatal(why)
	}
	if fx.removes() != 1 {
		t.Fatal("the half removed directory is removed before it is made again", fx.execs())
	}
}

// Docker refused the removal clearly: the volume and its directory are whole.
func TestARefusedPurgeIsKept(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", work, 0, work+"|"+mountpoint+"/"+key+"\n", "")
	fx.w.Purging(key)
	fx.w.Kept(key)
	_ = fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	n := len(fx.f.CallsOf("volume"))
	_ = fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	if len(fx.f.CallsOf("volume")) != n || fx.removes() != 0 {
		t.Fatal(fx.f.Joined())
	}
}

// A hold after the purge began wins: neither its git volume nor its directory goes.
func TestAHoldAfterThePurgeBeganKeepsItsDirectoryAndGitVolume(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", rootVol, 0, rootVol+"\n", "")
	fx.w.Purging(key)
	fx.f.AnswerFor("volume-inspect", work, 0, work+"|"+mountpoint+"/"+key+"\n", "") // held again
	_ = fx.w.Ensure(ctx, fx.d.Driver, key, deadline)
	fx.w.Remove(ctx, fx.d.Driver, key, deadline)
	for _, c := range fx.f.Joined() {
		if strings.HasPrefix(c, "volume rm") {
			t.Fatal(c)
		}
	}
	if fx.removes() != 0 || !fx.w.Made(key) {
		t.Fatal(fx.f.Joined())
	}
	// not held again: all goes
	fx.w.Purging(key)
	fx.w.Remove(ctx, fx.d.Driver, key, deadline)
	if fx.removes() != 1 || fx.w.Made(key) {
		t.Fatal(fx.f.Joined())
	}
}

// Review finding 10: why Binds was no answer is its own caller's, never another lane's.
func TestBindsSaysWhyOfItsOwnCall(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.f.AnswerFor("volume-inspect", rootVol, 1, "", "Cannot connect to the Docker daemon")
	if binds, why := fx.w.BindsWhy(ctx); binds || !strings.Contains(why, "Cannot connect") {
		t.Fatal(binds, why)
	}
	fx.absent(rootVol)
	if binds, why := fx.w.BindsWhy(ctx); binds || why != "" {
		t.Fatal(binds, why)
	}
	fx.setImage("")
	if binds, why := fx.w.BindsHeldWhy(ctx); binds || !strings.Contains(why, "which image") {
		t.Fatal(binds, why)
	}
	fx.setImage(selfImage)
	if binds, why := fx.w.BindsHeldWhy(ctx); !binds || why != "" {
		t.Fatal(binds, why)
	}
}
