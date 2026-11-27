package fake

import (
	"context"
	"errors"
	"testing"

	"github.com/kjulin/firehose/internal/forge"
)

func TestForge(t *testing.T) {
	ctx := context.Background()
	ref := forge.ChangeRef{Project: "g/p", IID: 1}
	f := New(forge.ChangeRequest{Ref: ref, HeadSHA: "aaa", State: forge.StateOpen})

	// Upsert: a foreign comment with the key is ignored, then created once, then updated.
	f.AddComment("mallory", "<!-- key --> forged")
	f.AddThread("alice", "please fix", false)
	for _, body := range []string{"<!-- key --> v1", "<!-- key --> v2"} {
		if err := f.UpsertComment(ctx, ref, "<!-- key -->", body); err != nil {
			t.Fatal(err)
		}
	}
	cs, _ := f.ListComments(ctx, ref)
	if len(cs) != 3 || cs[0].Body != "<!-- key --> forged" || !cs[1].Resolvable ||
		cs[2].Author != f.SelfName || cs[2].Body != "<!-- key --> v2" || !cs[2].CreatedAt.After(cs[1].CreatedAt) {
		t.Fatalf("comments = %+v", cs)
	}

	// CI: pops from the front, last repeats, unknown SHA is none; the hook can push.
	f.CI["aaa"] = []forge.CIStatus{{State: forge.CIRunning}, {State: forge.CIGreen}}
	f.OnCIStatus = func(n int) {
		if n == 4 {
			f.SetHead("bbb")
		}
	}
	for i, want := range []forge.CIState{forge.CIRunning, forge.CIGreen, forge.CIGreen} {
		if st, _ := f.CIStatus(ctx, ref, "aaa"); st.State != want {
			t.Errorf("CI call %d = %s, want %s", i+1, st.State, want)
		}
	}
	if st, _ := f.CIStatus(ctx, ref, "zzz"); st.State != forge.CINone {
		t.Errorf("unknown SHA = %s", st.State)
	}

	// The hook moved the head: the old SHA is refused, the new one works.
	if err := f.Approve(ctx, ref, "aaa"); !errors.Is(err, forge.ErrSHAMismatch) {
		t.Errorf("Approve stale = %v", err)
	}
	if err := f.Merge(ctx, ref, "aaa"); !errors.Is(err, forge.ErrSHAMismatch) {
		t.Errorf("Merge stale = %v", err)
	}
	boom := errors.New("boom")
	f.Err["Approve"] = boom
	if err := f.Approve(ctx, ref, "bbb"); err != boom {
		t.Errorf("Approve injected = %v", err)
	}
	delete(f.Err, "Approve")
	if err := errors.Join(f.Approve(ctx, ref, "bbb"), f.Merge(ctx, ref, "bbb")); err != nil {
		t.Fatal(err)
	}
	cr, _ := f.GetChange(ctx, ref)
	if cr.State != forge.StateMerged || len(f.Approved) != 1 || len(f.Merged) != 1 {
		t.Errorf("state = %s approved = %v merged = %v", cr.State, f.Approved, f.Merged)
	}

	f.Perms["alice"] = forge.PermWrite
	if p, _ := f.PermissionOf(ctx, "g/p", "alice"); p != forge.PermWrite {
		t.Errorf("perm = %v", p)
	}
	if p, _ := f.PermissionOf(ctx, "g/p", "nobody"); p != forge.PermNone {
		t.Errorf("perm = %v", p)
	}
}
