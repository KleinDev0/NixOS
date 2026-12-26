package main

// The certificate network: an SDN zone (VXLAN between the nodes) with one
// network in it and no gateway, so nothing on it reaches anything else.
// Made through the Proxmox API when the token may do that, otherwise with
// pvesh over root SSH.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/KleinDev0/NixOS/cli/state"
)

type sdnClient interface {
	read(ctx context.Context, path string) ([]byte, error)
	// write: create (POST) or set (PUT). A nil form is a call without any.
	write(ctx context.Context, create bool, path string, form url.Values) error
	how() string
}

// --- over the API

type sdnAPI struct{ a *pveAPI }

func (s sdnAPI) how() string { return "With the API token." }
func (s sdnAPI) read(ctx context.Context, path string) ([]byte, error) {
	return s.a.get(ctx, path, nil)
}

func (s sdnAPI) write(ctx context.Context, create bool, path string, form url.Values) error {
	m := http.MethodPut
	if create {
		m = http.MethodPost
	}
	a := s.a
	req, err := http.NewRequestWithContext(ctx, m, a.base+"/api2/json"+path, strings.NewReader(form.Encode()))
	if err != nil {
		return a.fail(state.APIFailed, "The Proxmox API address %s can't be used.", a.base)
	}
	req.Header.Set("Authorization", "PVEAPIToken="+a.tokenID+"="+string(a.secret))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return state.ErrCancelled
		}
		return a.transportError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusForbidden:
		return a.fail(state.APIForbidden, "The token %s is not allowed to change %s. Proxmox said: %s.", a.tokenID, path, statusLine(resp))
	}
	return a.fail(state.APIFailed, "The Proxmox API answered %s %s with %d. Proxmox said: %s.", m, path, resp.StatusCode, statusLine(resp))
}

// maySDN: the token has what the certificate network needs.
func (a *pveAPI) maySDN(ctx context.Context) bool {
	for path, privs := range map[string][]string{"/sdn": {"SDN.Allocate", "SDN.Audit"}, "/": {"Sys.Audit"}} {
		data, err := a.get(ctx, "/access/permissions", url.Values{"path": {path}})
		if err != nil {
			return false
		}
		for _, p := range privs {
			if !hasPriv(data, path, p) {
				return false
			}
		}
	}
	return true
}

// --- over SSH

type sdnSSH struct{ cl *Cluster }

func (s sdnSSH) how() string { return "Over root SSH." }
func (s sdnSSH) read(ctx context.Context, path string) ([]byte, error) {
	return s.cl.outputCtx(ctx, "", shjoin("pvesh", "get", path, "--output-format", "json"))
}

func (s sdnSSH) write(ctx context.Context, create bool, path string, form url.Values) error {
	args := []string{"pvesh", "set", path}
	if create {
		args[1] = "create"
	}
	var keys []string
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--"+k, form.Get(k))
	}
	_, err := s.cl.outputCtx(ctx, "", shjoin(args...))
	return err
}

// sdn: the API when the token may, SSH otherwise.
func (b *backend) sdn(ctx context.Context) (sdnClient, error) {
	cfg, _, err := b.config()
	if err != nil {
		return nil, err
	}
	if cfg.apiConfigured() {
		if a, err := b.apiClient(cfg); err == nil && a.maySDN(ctx) {
			return sdnAPI{a}, nil
		}
	}
	cl, err := b.cluster(ctx)
	if err != nil {
		return nil, err
	}
	return sdnSSH{cl}, nil
}

// --- what is there

type sdnChange struct {
	create bool
	path   string
	form   url.Values
	step   state.PlanStep
}

type sdnState struct {
	nodes    []string // online ones
	changes  []sdnChange
	blockers []string
	applied  bool // the network is up on every online node
}

func jsonList(b []byte) ([]map[string]json.RawMessage, error) {
	if s := bytes.TrimSpace(b); len(s) == 0 || bytes.Equal(s, []byte("null")) {
		return nil, nil
	}
	var l []map[string]json.RawMessage
	err := json.Unmarshal(b, &l)
	return l, err
}

func findBy(l []map[string]json.RawMessage, key, val string) map[string]json.RawMessage {
	for _, o := range l {
		if jsonString(o[key]) == val {
			return o
		}
	}
	return nil
}

// samePeers: the same addresses, in any order.
func samePeers(a string, b []string) bool {
	x := strings.FieldsFunc(a, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
	sort.Strings(x)
	return strings.Join(x, ",") == strings.Join(b, ",")
}

func readSDN(ctx context.Context, c sdnClient, s *tlsSettings) (*sdnState, error) {
	list := func(path string) ([]map[string]json.RawMessage, error) {
		b, err := c.read(ctx, path)
		if err != nil {
			return nil, err
		}
		l, err := jsonList(b)
		if err != nil {
			return nil, fmt.Errorf("unexpected reply from Proxmox for %s", path)
		}
		return l, nil
	}
	st := &sdnState{}
	status, err := list("/cluster/status")
	if err != nil {
		return nil, err
	}
	var peers []string
	for _, o := range status {
		if jsonString(o["type"]) != "node" {
			continue
		}
		n := jsonString(o["name"])
		ip, err := netip.ParseAddr(jsonString(o["ip"]))
		if !validNode(n) || err != nil {
			return nil, fmt.Errorf("Proxmox gives no usable address for the node %q", printable(n))
		}
		peers = append(peers, ip.String())
		if jsonScalar(o["online"]) == "1" {
			st.nodes = append(st.nodes, n)
		}
	}
	if len(peers) == 0 {
		return nil, errors.New("Proxmox lists no nodes")
	}
	sort.Strings(peers)
	sort.Strings(st.nodes)

	zones, err := list("/cluster/sdn/zones")
	if err != nil {
		return nil, err
	}
	form := url.Values{"peers": {strings.Join(peers, ",")}, "mtu": {strconv.Itoa(s.MTU)}}
	switch z := findBy(zones, "zone", s.Zone); {
	case z == nil:
		form.Set("zone", s.Zone)
		form.Set("type", "vxlan")
		st.changes = append(st.changes, sdnChange{true, "/cluster/sdn/zones", form, state.PlanStep{Target: "Proxmox", Action: "Create the network zone " + s.Zone,
			Detail: fmt.Sprintf("It joins the %d nodes with each other. %s", len(peers), c.how())}})
	case jsonString(z["type"]) != "vxlan":
		st.blockers = append(st.blockers, fmt.Sprintf("Proxmox already has an SDN zone called %s of another type. Change zone in %s to a free name.", s.Zone, tlsSettingsFile))
	case !samePeers(jsonString(z["peers"]), peers) || jsonScalar(z["mtu"]) != strconv.Itoa(s.MTU):
		st.changes = append(st.changes, sdnChange{false, "/cluster/sdn/zones/" + s.Zone, form, state.PlanStep{Target: "Proxmox", Action: "Correct the network zone " + s.Zone,
			Detail: "Its list of nodes or its packet size is not what it should be. " + c.how()}})
	}

	vnets, err := list("/cluster/sdn/vnets")
	if err != nil {
		return nil, err
	}
	vform := url.Values{"zone": {s.Zone}, "tag": {strconv.Itoa(s.Tag)}}
	switch v := findBy(vnets, "vnet", s.Bridge); {
	case v == nil:
		vform.Set("vnet", s.Bridge)
		st.changes = append(st.changes, sdnChange{true, "/cluster/sdn/vnets", vform, state.PlanStep{Target: "Proxmox", Action: "Create the network " + s.Bridge,
			Detail: "Without a gateway: nothing on it reaches the internet or your LAN. " + c.how()}})
	case jsonString(v["zone"]) != s.Zone || jsonScalar(v["tag"]) != strconv.Itoa(s.Tag):
		st.blockers = append(st.blockers, fmt.Sprintf("Proxmox already has a network called %s for something else. Change bridge in %s to a free name.", s.Bridge, tlsSettingsFile))
	}

	st.applied = len(st.changes) == 0 && len(st.blockers) == 0
	if st.applied {
		if st.applied, err = sdnUp(ctx, c, s, st.nodes); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// sdnUp: the zone is available on every one of the nodes.
func sdnUp(ctx context.Context, c sdnClient, s *tlsSettings, nodes []string) (bool, error) {
	for _, n := range nodes {
		b, err := c.read(ctx, "/nodes/"+n+"/sdn/zones")
		if err != nil {
			return false, err
		}
		l, err := jsonList(b)
		if err != nil {
			return false, fmt.Errorf("unexpected reply from Proxmox for the networks of %s", n)
		}
		if z := findBy(l, "zone", s.Zone); z == nil || jsonString(z["status"]) != "available" {
			return false, nil
		}
	}
	return true, nil
}

func (b *backend) planNetwork(ctx context.Context, s *tlsSettings) (state.Plan, error) {
	p := state.Plan{Title: "Create the certificate network",
		Summary: "A network inside Proxmox that only the CA and the services are on. Safe to repeat."}
	c, err := b.sdn(ctx)
	if err != nil {
		return p, err
	}
	st, err := readSDN(ctx, c, s)
	if err != nil {
		return p, err
	}
	p.Blockers = st.blockers
	if st.applied {
		p.Summary = "Nothing to do: the network is up on every node."
		return p, nil
	}
	for _, ch := range st.changes {
		p.Steps = append(p.Steps, ch.step)
	}
	p.Steps = append(p.Steps, state.PlanStep{Target: strings.Join(st.nodes, ", "), Action: "Apply Proxmox's network settings",
		Detail: "Every node reloads its network, which can interrupt connections for a moment."})
	p.Warnings = append(p.Warnings, "Applying also activates any other SDN change that is waiting in Proxmox (Datacenter, SDN). Do this at home, not over a connection that depends on these nodes.")
	if len(p.Blockers) > 0 {
		return p, nil
	}
	p.Run = b.runner(func(ctx context.Context) error {
		stepf("Creating the network")
		for _, ch := range st.changes {
			logf("%s", ch.step.Action)
			if err := c.write(ctx, ch.create, ch.path, ch.form); err != nil {
				return err
			}
		}
		stepf("Applying it on every node")
		if err := c.write(ctx, false, "/cluster/sdn", nil); err != nil {
			return err
		}
		for i := 0; i < 30; i++ {
			if opCancelled() {
				return errCancelled
			}
			sleepOp(2 * time.Second)
			// Reads can fail while the network reloads.
			if up, err := sdnUp(ctx, c, s, st.nodes); err == nil && up {
				logf("%s is up on %s", s.Bridge, strings.Join(st.nodes, " and "))
				return nil
			}
		}
		return fmt.Errorf("the network did not come up on every node within a minute. Look at Datacenter, SDN in Proxmox")
	})
	return p, nil
}
