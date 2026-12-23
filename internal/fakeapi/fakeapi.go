// Package fakeapi is an in-memory AGIdock API for tests. It reproduces the
// behaviour recorded against the live API on 2026-12-10: VMs are created
// stopped, resize/detach/rescue refuse a running VM, disks only grow,
// volumes come in 250 GB steps, names are not unique, idempotency keys replay
// stored responses, and retention keeps deleted resources as "retained".
//
// It stores every response under its Idempotency-Key, refusals included.
// Whether the live API does that for 409s is not documented, so the fake
// takes the stricter reading: a client that retries a refusal with the same
// key gets the refusal again.
package fakeapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Image is the single catalog entry, matching the live catalog's alias.
var Image = struct{ ID, Name, Version string }{"img_01FAKEUBUNTU2604", "ubuntu-lts", "26.04"}

// Fault makes the next Times matching requests fail before they run.
type Fault struct {
	Method     string
	PathPrefix string
	Status     int
	Code       string
	RetryAfter int
	Times      int
}

// Call is one request as the fake saw it.
type Call struct {
	Method, Path, Key string
	Status            int
}

// Server is a running fake.
type Server struct {
	*httptest.Server
	APIKey string

	mu        sync.Mutex
	seq       int
	vms       map[string]*vm
	volumes   map[string]*volume
	retention int
	idem      map[string]*stored
	faults    []*Fault
	calls     []Call
}

type vm struct {
	ID, Name, Image, Power, Status, IP, CreatedAt, PurgeAt string
	RAMMB, DiskGB                                          int64
	SSHKeys                                                []string
}

type volume struct {
	ID, Name, VMID, State, CreatedAt, PurgeAt string
	SizeGB                                    int64
}

type stored struct {
	hash   [32]byte
	done   bool
	status int
	body   []byte
}

// New starts a fake that accepts apiKey.
func New(apiKey string) *Server {
	s := &Server{APIKey: apiKey, vms: map[string]*vm{}, volumes: map[string]*volume{}, idem: map[string]*stored{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// Inject queues a fault.
func (s *Server) Inject(f Fault) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, &f)
}

// Calls returns the requests seen so far.
func (s *Server) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Call(nil), s.calls...)
}

// SetPower changes a VM's power out of band, as a human in the dashboard
// would.
func (s *Server) SetPower(id, power string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vms[id].Power = power
}

// VM returns a copy of a VM's record (ok=false if absent).
func (s *Server) VM(id string) (map[string]any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vms[id]
	if !ok {
		return nil, false
	}
	return s.vmJSON(v), true
}

// Counts returns how many VMs and volumes exist, retained ones included.
func (s *Server) Counts() (vms, volumes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.vms), len(s.volumes)
}

type resp struct {
	status int
	body   any
}

func problem(status int, code, detail string, extra ...any) resp {
	b := map[string]any{"code": code, "detail": detail, "status": status, "title": http.StatusText(status)}
	for i := 0; i+1 < len(extra); i += 2 {
		b[extra[i].(string)] = extra[i+1]
	}
	return resp{status, b}
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	key := r.Header.Get("Idempotency-Key")
	record := func(status int) {
		s.mu.Lock()
		s.calls = append(s.calls, Call{r.Method, r.URL.Path, key, status})
		s.mu.Unlock()
	}
	write := func(status int, b []byte, replayed bool) {
		w.Header().Set("Content-Type", "application/json")
		if replayed {
			w.Header().Set("Idempotency-Replayed", "true")
		}
		w.WriteHeader(status)
		_, _ = w.Write(b)
		record(status)
	}
	if r.Header.Get("Authorization") != "Bearer "+s.APIKey {
		b, _ := json.Marshal(problem(401, "unauthenticated", "missing or unknown API key").body)
		write(401, b, false)
		return
	}
	if f := s.takeFault(r); f != nil {
		if f.RetryAfter > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(f.RetryAfter))
		}
		b, _ := json.Marshal(problem(f.Status, f.Code, "injected fault").body)
		write(f.Status, b, false)
		return
	}
	if r.Method != http.MethodGet && key != "" {
		h := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), body...))
		s.mu.Lock()
		st, seen := s.idem[key]
		if seen {
			// Copy under the lock: the first request may still be filling it.
			st := *st
			s.mu.Unlock()
			switch {
			case st.hash != h:
				b, _ := json.Marshal(problem(409, "idempotency_key_reuse", "this Idempotency-Key was already used with a different request").body)
				write(409, b, false)
			case !st.done:
				w.Header().Set("Retry-After", "1")
				b, _ := json.Marshal(problem(409, "idempotency_in_progress", "an earlier request with this Idempotency-Key is still running").body)
				write(409, b, false)
			default:
				write(st.status, st.body, true)
			}
			return
		}
		st = &stored{hash: h}
		s.idem[key] = st
		s.mu.Unlock()
		out := s.route(r.Method, r.URL.Path, body)
		b, _ := json.Marshal(out.body)
		s.mu.Lock()
		st.done, st.status, st.body = true, out.status, b
		s.mu.Unlock()
		write(out.status, b, false)
		return
	}
	out := s.route(r.Method, r.URL.Path, body)
	b, _ := json.Marshal(out.body)
	write(out.status, b, false)
}

func (s *Server) takeFault(r *http.Request) *Fault {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.faults {
		if f.Times > 0 && (f.Method == "" || f.Method == r.Method) && strings.HasPrefix(r.URL.Path, f.PathPrefix) {
			f.Times--
			return f
		}
	}
	return nil
}

func (s *Server) route(method, path string, body []byte) resp {
	s.mu.Lock()
	defer s.mu.Unlock()
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 2 || parts[0] != "v1" {
		return problem(404, "route_unknown", "no such API route")
	}
	switch {
	case parts[1] == "images" && len(parts) == 2 && method == http.MethodGet:
		return resp{200, map[string]any{"images": []any{map[string]any{"id": Image.ID, "name": Image.Name, "version": Image.Version, "released_at": "2026-08-16T06:03:16Z"}}}}
	case parts[1] == "retention" && len(parts) == 2:
		if method == http.MethodPut {
			var in struct{ Days int }
			_ = json.Unmarshal(body, &in)
			s.retention = in.Days
		}
		return resp{200, map[string]any{"days": s.retention}}
	case parts[1] == "vms":
		return s.routeVMs(method, parts[2:], body)
	case parts[1] == "volumes":
		return s.routeVolumes(method, parts[2:], body)
	}
	return problem(404, "route_unknown", "no such API route")
}

func (s *Server) now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *Server) nextID(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s_01FAKE%06d", prefix, s.seq)
}

func (s *Server) purgeAt() string {
	return time.Now().UTC().Add(time.Duration(s.retention) * 24 * time.Hour).Format(time.RFC3339)
}

func cpuFor(ramMB int64) int64 { return (ramMB/1024 + 1) / 2 }

func validRAM(mb int64) bool  { return mb >= 1024 && mb <= 262144 && mb%1024 == 0 }
func validDisk(gb int64) bool { return gb >= 24 && gb <= 8192 && (gb-24)%8 == 0 }

func (s *Server) vmJSON(v *vm) map[string]any {
	var purge any
	if v.PurgeAt != "" {
		purge = v.PurgeAt
	}
	return map[string]any{
		"id": v.ID, "name": v.Name, "cpu": cpuFor(v.RAMMB), "ram_mb": v.RAMMB, "disk_gb": v.DiskGB,
		"image": v.Image, "status": v.Status, "power": v.Power, "state_detail": "", "ip": v.IP,
		"health": "ok", "rescue": false, "purge_at": purge, "created_at": v.CreatedAt,
	}
}

func (s *Server) volJSON(v *volume) map[string]any {
	var vmID, purge any
	if v.VMID != "" {
		vmID = v.VMID
	}
	if v.PurgeAt != "" {
		purge = v.PurgeAt
	}
	return map[string]any{"id": v.ID, "name": v.Name, "size_gb": v.SizeGB, "vm_id": vmID, "state": v.State, "state_detail": "", "purge_at": purge, "created_at": v.CreatedAt}
}

func (s *Server) attachedTo(vmID string) []string {
	var ids []string
	for _, v := range s.volumes {
		if v.VMID == vmID {
			ids = append(ids, v.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

func (s *Server) routeVMs(method string, rest []string, body []byte) resp {
	if len(rest) == 0 {
		switch method {
		case http.MethodGet:
			list := []any{}
			for _, v := range s.vms {
				list = append(list, s.vmJSON(v))
			}
			return resp{200, map[string]any{"vms": list}}
		case http.MethodPost:
			var in struct {
				Name    string   `json:"name"`
				RAMMB   int64    `json:"ram_mb"`
				DiskGB  int64    `json:"disk_gb"`
				Image   string   `json:"image"`
				SSHKeys []string `json:"ssh_keys"`
				CPU     *int64   `json:"cpu"`
			}
			if err := json.Unmarshal(body, &in); err != nil {
				return problem(400, "body_invalid", err.Error())
			}
			switch {
			case !validRAM(in.RAMMB):
				return problem(400, "ram_invalid", "ram_mb must be a whole number of GB between 1024 and 262144")
			case !validDisk(in.DiskGB):
				return problem(400, "disk_invalid", "disk_gb must be between 24 and 8192 in 8 GB steps")
			case in.CPU != nil && *in.CPU != cpuFor(in.RAMMB):
				return problem(400, "cpu_derived", "cpu is not a dial")
			case in.Image != Image.ID && in.Image != Image.Name:
				return problem(400, "image_unknown", "unknown image")
			case len(in.SSHKeys) == 0:
				return problem(400, "ssh_keys_required", "pass at least one public key")
			}
			for _, k := range in.SSHKeys {
				if !strings.HasPrefix(k, "ssh-") && !strings.HasPrefix(k, "ecdsa-") {
					return problem(409, "create_failed", "PVE: SSH public key validation error; the VM was rolled back")
				}
			}
			id := s.nextID("vm")
			s.vms[id] = &vm{ID: id, Name: in.Name, Image: Image.ID, Power: "stopped", Status: "active",
				IP: fmt.Sprintf("203.0.113.%d", s.seq%250+1), CreatedAt: s.now(), RAMMB: in.RAMMB, DiskGB: in.DiskGB, SSHKeys: in.SSHKeys}
			return resp{201, map[string]any{"id": id, "status": "active", "power": "stopped", "cpu": cpuFor(in.RAMMB), "ip": s.vms[id].IP, "health": "ok"}}
		}
	}
	v, ok := s.vms[rest[0]]
	if !ok {
		return problem(404, "vm_not_found", "no such VM in this project")
	}
	if len(rest) == 1 {
		switch method {
		case http.MethodGet:
			return resp{200, s.vmJSON(v)}
		case http.MethodDelete:
			if v.Status == "retained" {
				return resp{200, map[string]any{"status": "retained", "purge_at": v.PurgeAt}}
			}
			if vols := s.attachedTo(v.ID); len(vols) > 0 {
				return problem(409, "vm_has_volumes", "stop the VM and detach its volumes, then DELETE again", "volumes", vols)
			}
			if s.retention > 0 {
				v.Status, v.Power, v.PurgeAt = "retained", "stopped", s.purgeAt()
				return resp{200, map[string]any{"status": "retained", "purge_at": v.PurgeAt}}
			}
			delete(s.vms, v.ID)
			return resp{200, map[string]any{"status": "deleted", "purge_at": nil}}
		}
	}
	if len(rest) == 2 && rest[1] == "actions" && method == http.MethodPost {
		var in struct {
			Type   string `json:"type"`
			RAMMB  int64  `json:"ram_mb"`
			DiskGB int64  `json:"disk_gb"`
		}
		_ = json.Unmarshal(body, &in)
		if v.Status == "retained" && in.Type != "undelete" {
			return problem(409, "vm_retained", "undelete it first")
		}
		switch in.Type {
		case "start":
			v.Power = "running"
			return resp{200, map[string]any{"status": "ok", "power": "running"}}
		case "stop":
			v.Power = "stopped"
			return resp{200, map[string]any{"status": "ok", "power": "stopped"}}
		case "reboot":
			return resp{200, map[string]any{"status": "ok", "power": ""}}
		case "resize":
			if v.Power != "stopped" {
				return problem(409, "vm_not_stopped", "stop the VM before resizing")
			}
			if in.RAMMB != 0 && !validRAM(in.RAMMB) {
				return problem(400, "ram_invalid", "bad ram_mb")
			}
			if in.DiskGB != 0 {
				if !validDisk(in.DiskGB) {
					return problem(400, "disk_invalid", "bad disk_gb")
				}
				if in.DiskGB < v.DiskGB {
					return problem(400, "grow_only", "root disk resize is grow-only")
				}
				v.DiskGB = in.DiskGB
			}
			if in.RAMMB != 0 {
				v.RAMMB = in.RAMMB
			}
			return resp{200, map[string]any{"status": "ok", "power": ""}}
		case "undelete":
			if v.Status != "retained" {
				return problem(409, "not_retained", "not deleted")
			}
			v.Status, v.PurgeAt = "active", ""
			return resp{200, map[string]any{"status": "ok", "power": "stopped"}}
		}
		return problem(400, "action_unknown", "unknown action")
	}
	return problem(404, "route_unknown", "no such API route")
}

func (s *Server) routeVolumes(method string, rest []string, body []byte) resp {
	if len(rest) == 0 {
		switch method {
		case http.MethodGet:
			list := []any{}
			for _, v := range s.volumes {
				list = append(list, s.volJSON(v))
			}
			return resp{200, map[string]any{"volumes": list}}
		case http.MethodPost:
			var in struct {
				Name   string `json:"name"`
				SizeGB int64  `json:"size_gb"`
			}
			_ = json.Unmarshal(body, &in)
			if in.SizeGB < 250 || in.SizeGB%250 != 0 {
				return problem(400, "volume_size_invalid", "size_gb must be at least 250 and a multiple of 250")
			}
			id := s.nextID("vol")
			s.volumes[id] = &volume{ID: id, Name: in.Name, SizeGB: in.SizeGB, State: "detached", CreatedAt: s.now()}
			return resp{201, s.volJSON(s.volumes[id])}
		}
	}
	v, ok := s.volumes[rest[0]]
	if !ok {
		return problem(404, "volume_not_found", "no such volume in this project")
	}
	if len(rest) == 1 {
		switch method {
		case http.MethodGet:
			return resp{200, s.volJSON(v)}
		case http.MethodDelete:
			if v.VMID != "" {
				return problem(409, "must_detach_first", "deletion requires the volume detached")
			}
			if s.retention > 0 {
				v.State, v.PurgeAt = "retained", s.purgeAt()
				return resp{200, map[string]any{"state": "retained", "purge_at": v.PurgeAt}}
			}
			delete(s.volumes, v.ID)
			return resp{200, map[string]any{"state": "deleted"}}
		}
	}
	if len(rest) == 2 && rest[1] == "actions" && method == http.MethodPost {
		var in struct {
			Type   string `json:"type"`
			VMID   string `json:"vm_id"`
			SizeGB int64  `json:"size_gb"`
		}
		_ = json.Unmarshal(body, &in)
		if v.State == "retained" && in.Type != "undelete" {
			return problem(409, "volume_retained", "undelete it first")
		}
		switch in.Type {
		case "attach":
			if v.VMID != "" {
				return problem(409, "not_detached", "the volume must be detached first")
			}
			if _, ok := s.vms[in.VMID]; !ok {
				return problem(404, "vm_not_found", "no such VM")
			}
			v.VMID, v.State = in.VMID, "attached"
			return resp{200, map[string]any{"state": "attached", "vm_id": in.VMID, "size_gb": v.SizeGB}}
		case "detach":
			if v.VMID == "" {
				return problem(409, "not_attached", "the volume is not attached")
			}
			if vm := s.vms[v.VMID]; vm != nil && vm.Power != "stopped" {
				return problem(409, "vm_not_stopped", "stop the VM before detaching")
			}
			v.VMID, v.State = "", "detached"
			return resp{200, map[string]any{"state": "detached", "vm_id": "", "size_gb": v.SizeGB}}
		case "resize":
			if in.SizeGB < 250 || in.SizeGB%250 != 0 {
				return problem(400, "volume_size_invalid", "size_gb must be a multiple of 250")
			}
			if in.SizeGB < v.SizeGB {
				return problem(400, "grow_only", "volume resize is grow-only")
			}
			v.SizeGB = in.SizeGB
			// The live API answers vm_id "" here even while attached.
			return resp{200, map[string]any{"state": v.State, "vm_id": "", "size_gb": v.SizeGB}}
		case "undelete":
			if v.State != "retained" {
				return problem(409, "not_retained", "not deleted")
			}
			v.State, v.PurgeAt = "detached", ""
			return resp{200, map[string]any{"state": "detached"}}
		}
		return problem(400, "action_unknown", "unknown action")
	}
	return problem(404, "route_unknown", "no such API route")
}
