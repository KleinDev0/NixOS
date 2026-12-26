package main

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

type fakeSDN struct {
	data   map[string]string
	writes []string
}

func (f *fakeSDN) how() string { return "Pretend." }
func (f *fakeSDN) read(_ context.Context, p string) ([]byte, error) {
	if d, ok := f.data[p]; ok {
		return []byte(d), nil
	}
	return []byte("[]"), nil
}
func (f *fakeSDN) write(_ context.Context, create bool, p string, v url.Values) error {
	f.writes = append(f.writes, p+"?"+v.Encode())
	return nil
}

func TestReadSDN(t *testing.T) {
	s, err := (&Repo{Root: ".."}).tlsSettings()
	if err != nil {
		t.Fatal(err)
	}
	status := `[{"type":"cluster","name":"lab"},{"type":"node","name":"teki","ip":"192.0.2.11","online":1},{"type":"node","name":"mirai","ip":"192.0.2.10","online":1}]`
	zone := `[{"zone":"certs","type":"vxlan","peers":"192.0.2.11, 192.0.2.10","mtu":1450}]`
	vnet := `[{"vnet":"certnet","zone":"certs","tag":50}]`
	up := `[{"zone":"certs","status":"available"}]`
	for _, c := range []struct {
		name             string
		data             map[string]string
		changes, blocked int
		applied          bool
	}{
		{"nothing yet", map[string]string{}, 2, 0, false},
		{"all there", map[string]string{"/cluster/sdn/zones": zone, "/cluster/sdn/vnets": vnet, "/nodes/teki/sdn/zones": up, "/nodes/mirai/sdn/zones": up}, 0, 0, true},
		{"not applied on one node", map[string]string{"/cluster/sdn/zones": zone, "/cluster/sdn/vnets": vnet, "/nodes/teki/sdn/zones": up}, 0, 0, false},
		{"a node is missing", map[string]string{"/cluster/sdn/zones": strings.Replace(zone, "192.0.2.11, ", "", 1), "/cluster/sdn/vnets": vnet}, 1, 0, false},
		{"the names are taken", map[string]string{"/cluster/sdn/zones": `[{"zone":"certs","type":"simple"}]`, "/cluster/sdn/vnets": `[{"vnet":"certnet","zone":"other","tag":7}]`}, 0, 2, false},
	} {
		c.data["/cluster/status"] = status
		f := &fakeSDN{data: c.data}
		st, err := readSDN(context.Background(), f, s)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(st.changes) != c.changes || len(st.blockers) != c.blocked || st.applied != c.applied {
			t.Errorf("%s: %d changes, blockers %v, applied %v", c.name, len(st.changes), st.blockers, st.applied)
		}
		if len(f.writes) > 0 {
			t.Errorf("%s: reading changed something: %v", c.name, f.writes)
		}
		for _, ch := range st.changes {
			if g := ch.form.Get("gateway") + ch.form.Get("exitnodes"); g != "" {
				t.Errorf("%s: the network must have no way out: %s", c.name, g)
			}
			if p := ch.form.Get("peers"); p != "" && p != "192.0.2.10,192.0.2.11" {
				t.Errorf("%s: peers %s", c.name, p)
			}
		}
	}
}

// Until the certificates exist, every step of the setup says so and only
// reads.
func TestPlansBeforeSetup(t *testing.T) {
	b := &backend{repo: &Repo{Root: ".."}}
	if b.repo.tlsReady() {
		t.Skip("the certificates exist")
	}
	ctx := context.Background()
	for _, id := range []state.TLSStepID{state.TLSPublish, state.TLSCA, state.TLSServicePrefix + "music"} {
		p, err := b.PlanTLS(ctx, id)
		if err != nil || len(p.Blockers) == 0 || p.Run != nil {
			t.Errorf("%s: %+v %v", id, p, err)
		}
	}
	p, err := b.PlanTLS(ctx, state.TLSKeys)
	if err != nil || p.Run == nil || p.NeedsRole != state.Editor {
		t.Errorf("keys: %+v %v", p, err)
	}
	if _, err := b.PlanTLS(ctx, "service:headscale"); err == nil {
		t.Error("a host that is not on the certificate network was accepted")
	}
}
