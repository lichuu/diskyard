package app

import (
	"errors"
	"os"
	"strings"
	"testing"

	"diskyard/internal/model"
)

// A Time Machine share is refused on a public share and with a recycle
// bin, in preview and save alike; saved, it is written with fruit, the
// save says Samba must restart for Macs to find it (once, not on every
// later save), and the status asks about the saved Time Machine shares.
func TestTimeMachineShare(t *testing.T) {
	f := newFixture(t)
	f.addUser(t, "alice")
	sh := f.share("backups", "media")
	sh.SMB.TimeMachine = true
	for _, call := range []func() error{
		func() error { _, err := f.app.Preview(ctx, sh, ""); return err },
		func() error { _, err := f.app.CreateShare(ctx, 0, sh); return err },
	} {
		var ae *Error
		if err := call(); !errors.As(err, &ae) || ae.Code != CodeInvalid || !strings.Contains(ae.Msg, model.TimeMachineAccessMsg) {
			t.Fatalf("public: %v", err)
		}
	}
	sh.SMB.Access, sh.SMB.Users = model.AccessPrivate, map[string]string{"alice": model.PermRW}
	sh.SMB.RecycleBin = true
	if _, err := f.app.CreateShare(ctx, 0, sh); err == nil || !strings.Contains(err.Error(), model.TimeMachineRecycleBinMsg) {
		t.Fatalf("recycle bin: %v", err)
	}
	sh.SMB.RecycleBin, sh.SMB.TimeMachineMaxGB = false, 750
	res, err := f.app.CreateShare(ctx, 0, sh)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "restart Samba") || !strings.Contains(res.Warnings[0], "beta") {
		t.Errorf("warnings %q", res.Warnings)
	}
	data, err := os.ReadFile(f.app.Sys.Cfg.SambaInclude)
	if err != nil || !strings.Contains(string(data), "vfs objects = fruit streams_xattr\n") || !strings.Contains(string(data), "fruit:time machine max size = 750G\n") {
		t.Errorf("%s %v", data, err)
	}
	sh.Comment = "Macs"
	if res, err := f.app.UpdateShare(ctx, res.Revision, "backups", sh); err != nil || len(res.Warnings) != 0 {
		t.Errorf("second save: %+v %v", res, err)
	}
	v, err := f.app.TimeMachine(ctx, "")
	if err != nil || len(v.Shares) != 1 || v.Shares[0] != "backups" || v.State == "" || v.Beta != model.TimeMachineBeta {
		t.Errorf("status %+v %v", v, err)
	}
}
