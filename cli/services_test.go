package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/KleinDev0/NixOS/cli/state"
)

func TestParseServices(t *testing.T) {
	out := `{"everywhere":{"tcp":[22],"tcpRanges":[],"udp":[],"udpRanges":[{"from":41000,"to":42000}]},"tailnetName":"tunes","webPort":"4533"}
udp   UNCONN 0      0            0.0.0.0:41641      0.0.0.0:*    users:(("tailscaled",pid=9,fd=17))
udp   UNCONN 0      0      127.0.0.53%lo:53         0.0.0.0:*    users:(("systemd-resolve",pid=7,fd=11))
tcp   LISTEN 0      4096       127.0.0.1:8080       0.0.0.0:*    users:(("headscale",pid=5,fd=3))
tcp   LISTEN 0      128          0.0.0.0:22         0.0.0.0:*    users:(("sshd",pid=3,fd=6))
tcp   LISTEN 0      128             [::]:22            [::]:*    users:(("sshd",pid=3,fd=7))
tcp   LISTEN 0      4096               *:4533             *:*    users:(("navidrome",pid=4,fd=9))
tcp   LISTEN 0      4096           [::1]:9000          [::]:*
--units
3	sshd.service	SSH Daemon
4	navidrome.service	Navidrome Media Server
5	headscale.service	headscale coordination server for Tailscale
9	tailscaled.service	Tailscale node agent
`
	hs := parseServices("music", out)
	if !hs.Recorded || hs.TailnetName != "tunes" || hs.WebPort != "4533" {
		t.Errorf("recorded: %+v", hs)
	}
	want := []state.OpenPort{
		{Proto: "tcp", Port: 22, Process: "sshd", Unit: "sshd.service", What: "SSH Daemon", Reach: state.ReachEverywhere},
		{Proto: "tcp", Port: 4533, Process: "navidrome", Unit: "navidrome.service", What: "Navidrome Media Server", Reach: state.ReachTailnet},
		{Proto: "udp", Port: 41641, Process: "tailscaled", Unit: "tailscaled.service", What: "Tailscale node agent", Reach: state.ReachEverywhere},
		{Proto: "tcp", Port: 8080, Process: "headscale", Unit: "headscale.service", What: "headscale coordination server for Tailscale", Reach: state.ReachInside},
		{Proto: "tcp", Port: 9000, Reach: state.ReachInside},
		{Proto: "udp", Port: 53, Process: "systemd-resolve", Reach: state.ReachInside},
	}
	if !reflect.DeepEqual(hs.Ports, want) {
		t.Errorf("ports:\n got %+v\nwant %+v", hs.Ports, want)
	}
	if hs := parseServices("music", "\ntcp LISTEN 0 1 0.0.0.0:22 0.0.0.0:*\n--units\n"); hs.Recorded || len(hs.Ports) != 1 || hs.Ports[0].Reach != state.ReachEverywhere {
		t.Errorf("an older container: %+v", hs)
	}
}

func TestHostSettingsAndConf(t *testing.T) {
	for _, c := range []struct {
		s  state.HostSettings
		ok bool
	}{
		{state.HostSettings{}, true},
		{state.HostSettings{TailnetName: "my-music", WebPort: "4533"}, true},
		{state.HostSettings{TailnetName: "Music"}, false},
		{state.HostSettings{TailnetName: "a.b"}, false},
		{state.HostSettings{TailnetName: "-a"}, false},
		{state.HostSettings{WebPort: "80"}, false},
		{state.HostSettings{WebPort: "0"}, false},
		{state.HostSettings{WebPort: "70000"}, false},
		{state.HostSettings{WebPort: "1;x"}, false},
	} {
		if errs := checkHostSettings(c.s); (len(errs) == 0) != c.ok {
			t.Errorf("%+v: %v", c.s, errs)
		}
	}
	s := setConf("# note\nCORES=3", "WEB_PORT", "4533", "why")
	s = setConf(s, "WEB_PORT", "", "why")
	if s != "# note\nCORES=3\n# why\nWEB_PORT=\n" {
		t.Errorf("conf: %q", s)
	}
	if _, err := parseContainerConf(strings.NewReader("WEB_PORT=70000\n"), "x"); err == nil {
		t.Error("port 70000 accepted")
	}
}

func TestBackupStores(t *testing.T) {
	st := parseBackupStores("Name Type Status Total Used Available %\nlocal dir active 1000 500 500 50.00%\nbig nfs active 9000 1000 8000 11.11%\nold dir inactive 0 0 99999 0.00%\n")
	if st == nil || st.name != "big" || st.free != 8000*1024 {
		t.Errorf("store: %+v", st)
	}
	if parseBackupStores("Name Type Status Total Used Available %\n") != nil {
		t.Error("a store out of nothing")
	}
	// Only nixlxc's own, unprotected ones beyond the newest three.
	n := `"notes":"` + backupNote + `"`
	got := oldBackups([]byte(`[{"volid":"a1","ctime":1,` + n + `},{"volid":"a5","ctime":5,` + n + `},{"volid":"a3","ctime":3,` + n + `},
		{"volid":"mine","ctime":0,"notes":"weekly"},{"volid":"none","ctime":0},{"volid":"a0","ctime":0,"protected":1,` + n + `},{"volid":"a4","ctime":4,` + n + `},{"volid":"a2","ctime":2,"protected":0,` + n + `}]`))
	if !reflect.DeepEqual(got, []string{"a2", "a1"}) {
		t.Errorf("old backups: %v", got)
	}
}
