package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// BusinessService is a light CMDB node: business → hosts / k8s / datasources.
type BusinessService struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Owner         string   `json:"owner,omitempty"`
	Env           string   `json:"env,omitempty"` // prod|staging|dev
	Description   string   `json:"description,omitempty"`
	HostIDs       []string `json:"host_ids,omitempty"`
	K8sRefs       []string `json:"k8s_refs,omitempty"` // cluster/ns/kind/name or free-form
	DataSourceIDs []string `json:"datasource_ids,omitempty"`
	ChildIDs      []string `json:"child_ids,omitempty"`
	UpdatedAt     int64    `json:"updated_at,omitempty"`
}

func (cs *ConfigStore) BusinessServices() []BusinessService {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	out := make([]BusinessService, len(cs.cfg.BusinessServices))
	copy(out, cs.cfg.BusinessServices)
	return out
}

func (cs *ConfigStore) UpsertBusinessService(in BusinessService) (BusinessService, error) {
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return BusinessService{}, fmt.Errorf("服务名称不能为空")
	}
	in.UpdatedAt = time.Now().Unix()
	cs.mu.Lock()
	if in.ID == "" {
		in.ID = "svc_" + genToken()[:10]
		cs.cfg.BusinessServices = append(cs.cfg.BusinessServices, in)
	} else {
		found := false
		for i := range cs.cfg.BusinessServices {
			if cs.cfg.BusinessServices[i].ID == in.ID {
				cs.cfg.BusinessServices[i] = in
				found = true
				break
			}
		}
		if !found {
			cs.cfg.BusinessServices = append(cs.cfg.BusinessServices, in)
		}
	}
	// save() 自己再拿 RLock 做快照；这里必须先 Unlock，否则写锁+读锁同协程死锁，
	// 整个 ConfigStore（含登录/设置/任何配置读写）一并挂死。
	cs.mu.Unlock()
	return in, cs.save()
}

func (cs *ConfigStore) DeleteBusinessService(id string) error {
	cs.mu.Lock()
	kept := cs.cfg.BusinessServices[:0]
	for _, s := range cs.cfg.BusinessServices {
		if s.ID != id {
			kept = append(kept, s)
		}
	}
	cs.cfg.BusinessServices = kept
	cs.mu.Unlock()
	return cs.save()
}

func (cs *ConfigStore) FindBusinessService(id string) (BusinessService, bool) {
	id = strings.TrimSpace(id)
	for _, s := range cs.BusinessServices() {
		if s.ID == id || s.Name == id {
			return s, true
		}
	}
	return BusinessService{}, false
}

// businessServiceByID looks a service up by its exact ID only. Mutations must not
// use FindBusinessService: it also matches by name, so the record that was checked
// could differ from the one UpsertBusinessService / DeleteBusinessService (by ID)
// then replaces.
func (cs *ConfigStore) businessServiceByID(id string) (BusinessService, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return BusinessService{}, false
	}
	for _, s := range cs.BusinessServices() {
		if s.ID == id {
			return s, true
		}
	}
	return BusinessService{}, false
}

// serviceVisibleTo reports whether a host-scoped caller (can != nil) may see svc:
// host-less services are platform-level and visible to everyone; a host-bound one
// needs every bound host in scope — the rule requireHostIDsAccess applies to the
// service's impact / edit / delete endpoints.
func serviceVisibleTo(can func(string) bool, svc BusinessService) bool {
	return allHostsAllowed(can, svc.HostIDs)
}

type ServiceImpact struct {
	Service       BusinessService  `json:"service"`
	Hosts         []string         `json:"hosts"`
	OpenIncidents []map[string]any `json:"open_incidents"`
	RecentChanges []ChangeListRow  `json:"recent_changes"`
	DataSources   []string         `json:"datasources,omitempty"`
}

// computeServiceImpact is the unrestricted impact (internal callers such as the
// incident-loop verifier).
func (s *Server) computeServiceImpact(svc BusinessService) ServiceImpact {
	return s.computeServiceImpactFor(svc, nil)
}

// computeServiceImpactFor narrows the impact to what can (nil = unrestricted) may
// see. Incidents and changes are also pulled in by a service link / service name,
// whatever host they sit on, so gating only svc.HostIDs is not enough: a host-less
// service (which any scoped operator can create) would otherwise list every foreign
// incident and change that mentions its name.
func (s *Server) computeServiceImpactFor(svc BusinessService, can func(string) bool) ServiceImpact {
	out := ServiceImpact{Service: svc, Hosts: append([]string{}, svc.HostIDs...), DataSources: append([]string{}, svc.DataSourceIDs...)}
	hostSet := map[string]bool{}
	for _, h := range svc.HostIDs {
		hostSet[h] = true
	}
	since := time.Now().Add(-14 * 24 * time.Hour).Unix()
	if s.incidents != nil {
		for _, inc := range s.incidents.List() {
			if inc.Status == "resolved" {
				continue
			}
			if can != nil && strings.TrimSpace(inc.HostID) != "" && !can(inc.HostID) {
				continue
			}
			if hostSet[inc.HostID] || serviceMentionsIncident(svc, inc) {
				out.OpenIncidents = append(out.OpenIncidents, map[string]any{
					"id": inc.ID, "title": inc.Title, "severity": inc.Severity, "host_id": inc.HostID,
				})
			}
		}
	}
	if s.changes != nil {
		var recent []ChangeRecord
		for _, c := range s.changes.List() {
			if c.StartedAt < since {
				continue
			}
			if !allHostsAllowed(can, changeRecordHostIDs(c)) {
				continue
			}
			if changeTouchesService(c, svc, hostSet) {
				recent = append(recent, c)
			}
		}
		if len(recent) > 20 {
			recent = recent[:20]
		}
		// List projection: the runbooks stay behind GET /changes/{id}.
		out.RecentChanges = changeListRows(recent)
	}
	return out
}

func serviceMentionsIncident(svc BusinessService, inc Incident) bool {
	for _, l := range inc.Links {
		if l.Type == "service" && (l.ID == svc.ID || l.ID == svc.Name) {
			return true
		}
	}
	return false
}

func changeTouchesService(c ChangeRecord, svc BusinessService, hostSet map[string]bool) bool {
	for _, h := range c.HostIDs {
		if hostSet[h] {
			return true
		}
	}
	for _, name := range c.Services {
		if name == svc.Name || name == svc.ID {
			return true
		}
	}
	for _, l := range c.Links {
		if l.Type == "service" && (l.ID == svc.ID || l.ID == svc.Name) {
			return true
		}
		if l.Type == "host" && hostSet[l.ID] {
			return true
		}
	}
	return false
}

func (s *Server) handleListBusinessServices(w http.ResponseWriter, r *http.Request) {
	list := s.cfg.BusinessServices()
	if can := s.listHostAccess(r); can != nil {
		kept := make([]BusinessService, 0, len(list))
		for _, svc := range list {
			if serviceVisibleTo(can, svc) {
				kept = append(kept, svc)
			}
		}
		list = kept
	}
	writeJSON(w, http.StatusOK, list)
}

// autoServiceEdgeID is the topology edge handleUpsertBusinessService maintains for
// one (service, host) binding.
func autoServiceEdgeID(svcID, hostID string) string {
	return "auto-svc-" + svcID + "-" + hostID
}

func (s *Server) handleUpsertBusinessService(w http.ResponseWriter, r *http.Request) {
	var in BusinessService
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	// An upsert carrying an existing id REPLACES that service wholesale, so the stored
	// record is checked with the same rule as delete: otherwise a scoped operator could
	// post {id:<foreign service>, host_ids:[]} and wipe / retarget a service bound to
	// hosts outside their scope (after which its impact is readable as a host-less one).
	in.ID = strings.TrimSpace(in.ID)
	prev, hadPrev := s.cfg.businessServiceByID(in.ID)
	if hadPrev && !s.requireHostIDsAccess(w, r, prev.HostIDs) {
		return
	}
	// 业务服务把 host_ids 写进 CMDB 并自动挂拓扑边；受限账号不能绑定范围外主机，
	// 否则随后 /services/{id}/impact 会把外机未决事件/变更一并翻出来。
	if !s.requireHostIDsAccess(w, r, in.HostIDs) {
		return
	}
	out, err := s.cfg.UpsertBusinessService(in)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if hadPrev {
		// Hosts dropped from the service: their auto "runs_on" edges would otherwise
		// keep the old binding alive in the topology / RCA.
		keep := map[string]bool{}
		for _, hid := range out.HostIDs {
			keep[strings.TrimSpace(hid)] = true
		}
		for _, hid := range prev.HostIDs {
			if hid = strings.TrimSpace(hid); hid != "" && !keep[hid] {
				_ = s.cfg.DeleteTopologyEdge(autoServiceEdgeID(prev.ID, hid))
			}
		}
	}
	for _, hid := range out.HostIDs {
		hid = strings.TrimSpace(hid)
		if hid == "" {
			continue
		}
		_, _ = s.cfg.UpsertTopologyEdge(TopologyEdge{
			ID:   autoServiceEdgeID(out.ID, hid),
			From: "svc:" + out.Name,
			To:   "host:" + hid,
			Kind: "runs_on",
			Note: "business service",
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDeleteBusinessService(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	svc, ok := s.cfg.businessServiceByID(id)
	if ok && !s.requireHostIDsAccess(w, r, svc.HostIDs) {
		return
	}
	_ = s.cfg.DeleteBusinessService(id)
	if ok {
		for _, hid := range svc.HostIDs {
			if hid = strings.TrimSpace(hid); hid != "" {
				_ = s.cfg.DeleteTopologyEdge(autoServiceEdgeID(svc.ID, hid))
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBusinessServiceImpact(w http.ResponseWriter, r *http.Request) {
	svc, ok := s.cfg.FindBusinessService(r.PathValue("id"))
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "service not found"})
		return
	}
	if !s.requireHostIDsAccess(w, r, svc.HostIDs) {
		return
	}
	writeJSON(w, http.StatusOK, s.computeServiceImpactFor(svc, s.listHostAccess(r)))
}

func (s *Server) handleChangeImpact(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	rec, ok := s.changes.Get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	// /impact and /blast-radius return the full record (plans, host_ids, approver):
	// same gate as GET /changes/{id}.
	if !s.requireChangeAccess(w, r, rec) {
		return
	}
	can := s.listHostAccess(r)
	hostSet := map[string]bool{}
	for _, h := range rec.HostIDs {
		hostSet[h] = true
	}
	var matched []BusinessService
	for _, svc := range s.cfg.BusinessServices() {
		if !serviceVisibleTo(can, svc) {
			continue
		}
		hs := map[string]bool{}
		for _, h := range svc.HostIDs {
			hs[h] = true
		}
		if changeTouchesService(rec, svc, hs) {
			matched = append(matched, svc)
		}
	}
	var open []map[string]any
	if s.incidents != nil {
		for _, inc := range s.filterIncidentsForUser(r, s.incidents.List()) {
			if inc.Status == "resolved" {
				continue
			}
			if hostSet[inc.HostID] {
				open = append(open, map[string]any{"id": inc.ID, "title": inc.Title, "severity": inc.Severity})
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"change": rec, "services": matched, "open_incidents": open, "hosts": rec.HostIDs,
	})
}
