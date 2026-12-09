package app

import (
	"context"
	"fmt"

	"diskyard/internal/model"
	"diskyard/internal/system"
)

// TimeMachineView is GET /api/smb/timemachine: whether this server tells
// Macs about its Time Machine shares (system.TimeMachine), plus the beta
// sentence every place that offers Time Machine shows.
type TimeMachineView struct {
	system.TimeMachineStatus
	Beta string `json:"beta"`
}

// TimeMachine reports whether the Time Machine shares are announced to
// Macs. With share set it asks about that one name only, saved or not (the
// editor asks before a share is saved); without, about every saved share
// with Time Machine on. It only reads.
func (a *App) TimeMachine(ctx context.Context, share string) (TimeMachineView, error) {
	names := []string{}
	if share != "" {
		if !model.ValidName(share) {
			return TimeMachineView{}, invalid("%q is not a share name.", share)
		}
		names = append(names, share)
	} else {
		a.mu.Lock()
		st, err := a.load()
		a.mu.Unlock()
		if err != nil {
			return TimeMachineView{}, err
		}
		names = append(names, st.TimeMachineShares()...)
	}
	return TimeMachineView{TimeMachineStatus: a.Sys.TimeMachine(ctx, names), Beta: model.TimeMachineBeta}, nil
}

// timeMachineWarnings are what saving sh as a Time Machine share should
// say: that Samba announces it only once restarted, when it was not a Time
// Machine share under this name before (cur is the state before the
// change), and a filesystem without the extended attributes it needs.
func (a *App) timeMachineWarnings(cur *model.State, sh *model.Share) []string {
	if !sh.SMB.Enabled || !sh.SMB.TimeMachine {
		return nil
	}
	var out []string
	if i := cur.Find(sh.Name); i < 0 || !cur.Shares[i].SMB.Enabled || !cur.Shares[i].SMB.TimeMachine || cur.Shares[i].Name != sh.Name {
		out = append(out, fmt.Sprintf("Samba announces Time Machine shares to Macs only when it starts, so restart Samba (systemctl restart smbd, or smb on Arch) for Macs to find %s on their own. %s", sh.Name, model.TimeMachineBeta))
	}
	return append(out, a.Sys.TimeMachineXattrWarnings(sh.Path)...)
}
