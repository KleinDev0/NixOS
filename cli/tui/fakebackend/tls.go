package fakebackend

import (
	"context"
	"strings"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

var _ state.TLSBackend = (*Fake)(nil)

const (
	FakeCertURL = "https://raw.githubusercontent.com/KleinDev0/NixOS/main/certs/root.cer"
	FakePEMURL  = "https://raw.githubusercontent.com/KleinDev0/NixOS/main/certs/root.pem"
	FakeRootFP  = "5C:0E:77:21:9A:F4:3B:D8:60:1F:A2:C9:44:7D:E3:18:B6:52:0D:8F:C1:39:EA:74:05:9B:D6:2C:F8:11:A7:4E"
)

func (f *Fake) TLS(ctx context.Context) (state.TLSSnapshot, error) {
	if err := f.pause(ctx, 500*time.Millisecond); err != nil {
		return state.TLSSnapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	done := f.opts.TLSDone
	if f.tlsDone > done {
		done = f.tlsDone
	}
	s := state.TLSSnapshot{At: time.Now(), Domain: "c2", CertURL: FakeCertURL, PEMURL: FakePEMURL, Published: state.No,
		Services: []state.TLSService{{Host: "immich", URL: "https://immich.c2"}, {Host: "music", URL: "https://music-01.c2"}},
		Steps: []state.TLSStep{
			{ID: state.TLSNetwork, Title: "Create the certificate network", Note: "Not made yet."},
			{ID: state.TLSKeys, Title: "Make the root certificate", Note: "Not made yet."},
			{ID: state.TLSPublish, Title: "Put it on GitHub", Note: "After it is made."},
			{ID: state.TLSCA, Title: "Set up the CA container", Note: "Not deployed yet."},
			{ID: state.TLSNames, Title: "Use .c2 on the tailnet", Note: "The tailnet's names don't end in .c2 yet."},
			{ID: state.TLSServicePrefix + "immich", Title: "Turn on HTTPS for immich", Note: "Not on yet. HTTP works as before."},
			{ID: state.TLSServicePrefix + "music", Title: "Turn on HTTPS for music", Note: "Not on yet. HTTP works as before."},
		}}
	for i := range s.Steps {
		s.Steps[i].Done, s.Steps[i].Waits = state.No, i > done
		if i < done {
			s.Steps[i].Done, s.Steps[i].Note = state.Yes, "Done."
		}
	}
	if done >= 2 {
		s.Fingerprint = FakeRootFP
		s.RootExpires, s.IntermediateExpires = time.Now().AddDate(10, 0, 0), time.Now().AddDate(2, 0, 0)
	}
	if done >= 3 {
		s.Published = state.Yes
	}
	return s, nil
}

func (f *Fake) PlanTLS(ctx context.Context, step state.TLSStepID) (state.Plan, error) {
	f.record("PlanTLS " + string(step))
	return state.Plan{Title: "Step " + string(step), Summary: "A pretend step.",
		Steps: []state.PlanStep{{Target: "Proxmox", Action: "Do the step " + strings.TrimPrefix(string(step), state.TLSServicePrefix)}},
		Run: func(ctx context.Context, p state.Progress) error {
			p.Step("Doing it")
			f.mu.Lock()
			f.tlsDone = max(f.tlsDone, f.opts.TLSDone) + 1
			f.mu.Unlock()
			return f.pause(ctx, time.Second)
		}}, nil
}

func (f *Fake) PlanRenewIntermediate(context.Context) (state.Plan, error) {
	f.record("PlanRenewIntermediate")
	return state.Plan{Title: "Renew the intermediate certificate", Run: func(context.Context, state.Progress) error { return nil }}, nil
}
