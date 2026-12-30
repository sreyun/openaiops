package main

import (
	"net/http"
	"strings"
	"time"
)

// collectAlerts gathers all alerts (active + resolved history) with RBAC filtering.
// This is extracted from handleAlerts for reuse by handleAlertsSummary.
func (s *Server) collectAlerts(r *http.Request) []Alert {
	if r == nil {
		return s.collectAlertsWith(nil, false)
	}
	return s.collectAlertsWith(s.listHostAccess(r), r.URL.Query().Get("history") == "true")
}

// collectAlertsWith is the body of GET /api/v1/alerts for a host predicate
// (nil = unrestricted caller). The WebSocket push builds its "alerts" frame from the
// same function, so both channels show the same list: ack/silence status, firing
// since, synthetic-check down alerts and recently resolved history included. They
// used to differ, and every 3-second push re-rendered acknowledged alerts as
// un-acked and dropped resolved / check-down rows until the next REST poll.
//
// Every host-derived alert carries its HostID, so evaluating all hosts and then
// filtering by can is the same as evaluating only the caller's hosts.
func (s *Server) collectAlertsWith(can func(string) bool, showHistory bool) []Alert {
	return s.collectAlertsFrom(s.store.ListHosts(), can, showHistory)
}

// collectAlertsFrom is collectAlertsWith over an already-listed host slice (all
// hosts; can narrows the result).
func (s *Server) collectAlertsFrom(hosts []*Host, can func(string) bool, showHistory bool) []Alert {
	th := s.cfg.Thresholds()
	alerts := Evaluate(hosts, th)
	// Forward (port-forwarding subsystem) alerts are counted by /summary and fired by
	// the notifier; listing them here keeps the list consistent with those counts.
	if s.forward != nil {
		alerts = append(alerts, EvaluateForward(s.forward.Snapshot(), th)...)
	}
	alerts = append(alerts, EvaluateHyperV(s.hv)...)
	alerts = append(alerts, EvaluateSNMP(s.snmp, th)...)
	alerts = append(alerts, EvaluateNetFlow(s.nf, th)...)
	alerts = s.cfg.decorateAlertGroups(alerts) // same group chip as the list / notifications
	var since map[string]int64
	if s.notifier != nil {
		since = s.notifier.ActiveSince()
	}
	states := s.store.AlertStates()
	for i := range alerts {
		if t, ok := since[alertKey(alerts[i])]; ok {
			alerts[i].Since = t
		}
		alerts[i].Status = states[alertKey(alerts[i])]
	}
	if s.checks != nil {
		alerts = append(alerts, s.checks.DownAlerts()...)
	}
	for i := range alerts {
		if alerts[i].Status == "" {
			if st, ok := states[alertKey(alerts[i])]; ok {
				alerts[i].Status = st
			}
		}
	}
	// Append resolved alerts from persistent history
	sevenDaysAgo := time.Now().Unix() - 7*86400
	for _, rec := range s.store.AlertHistory(200, false) {
		if rec.ResolvedAt == 0 {
			continue
		}
		if !showHistory && rec.ResolvedAt < sevenDaysAgo {
			continue
		}
		alerts = append(alerts, Alert{
			HostID:    rec.HostID,
			Hostname:  rec.Hostname,
			IP:        rec.IP,
			Level:     rec.Level,
			Type:      rec.Type,
			Scope:     rec.Scope,
			Since:     rec.FiredAt,
			Message:   rec.Message,
			Value:     rec.Value,
			Timestamp: rec.ResolvedAt,
			Status:    "resolved",
		})
	}
	alerts = filterAlertsByHost(alerts, can)
	if alerts == nil {
		alerts = []Alert{}
	}
	return alerts
}

// filterAlertsByHost keeps host-less (platform) alerts and those whose host can
// accepts; a nil predicate keeps everything. Same rule as filterAlertsForUser.
func filterAlertsByHost(alerts []Alert, can func(string) bool) []Alert {
	if can == nil {
		return alerts
	}
	out := make([]Alert, 0, len(alerts))
	for _, a := range alerts {
		if a.HostID == "" || can(a.HostID) {
			out = append(out, a)
		}
	}
	return out
}

// summaryAlertSet is the alert population GET /api/v1/summary counts (and the
// push "summary" frame mirrors): live evaluation of hosts plus synthetic checks,
// port forwarding, Hyper-V, SNMP and NetFlow — no ack status, no history.
func (s *Server) summaryAlertSet(hosts []*Host, th Thresholds) []Alert {
	out := Evaluate(hosts, th)
	if s.checks != nil {
		out = append(out, s.checks.DownAlerts()...)
	}
	if s.forward != nil {
		out = append(out, EvaluateForward(s.forward.Snapshot(), th)...)
	}
	out = append(out, EvaluateHyperV(s.hv)...)
	out = append(out, EvaluateSNMP(s.snmp, th)...)
	out = append(out, EvaluateNetFlow(s.nf, th)...)
	return out
}

// countAlertLevels splits alerts into critical vs everything else (warning), the
// way the overview cards count them.
func countAlertLevels(alerts []Alert) (crit, warn int) {
	for _, a := range alerts {
		if a.Level == "critical" {
			crit++
		} else {
			warn++
		}
	}
	return crit, warn
}

// licenseStatus returns the current license status backed by LicenseHub Ed25519 verification.
func (s *Server) licenseStatus() licenseStatusResult {
	st := s.currentLicenseStatus()
	isActivated := st.Edition != "community" && (st.State == "valid" || st.State == "grace")
	customer := st.Customer
	if st.Edition != "community" || st.Serial != "" || strings.Contains(customer, "@") {
		customer = ""
	}
	buyURL := st.BuyURL
	vendor := "sreyun"
	if isActivated {
		buyURL = ""
		vendor = ""
	}
	res := licenseStatusResult{
		State:       "active",
		DaysLeft:    9999,
		MaxHosts:    st.Limits.MaxHosts,
		ReadOnly:    false,
		Enforced:    false,
		Vendor:      vendor,
		InstallID:   st.MachineCode,
		Edition:     st.Edition,
		Customer:    customer,
		Serial:      st.Serial,
		ExpiresAt:   st.ExpiresAt,
		BuyURL:      buyURL,
		UpgradePath: st.UpgradePath,
		Error:       st.Reason,
	}
	switch st.State {
	case "valid", "demo":
		res.State = "active"
	case "grace":
		res.State = "grace"
	case "expired":
		res.State = "expired"
	case "invalid":
		res.State = "invalid"
	default:
		res.State = "unlicensed"
	}
	if st.ExpiresAt != "" && !st.Perpetual {
		if t, ok := parseLicenseTime(st.ExpiresAt); ok {
			res.DaysLeft = int(time.Until(t).Hours() / 24)
		}
	}
	return res
}

// handleLicense serves GET /api/v1/license for the settings page's license
// card with real LicenseHub status and machine fingerprint.
func (s *Server) handleLicense(w http.ResponseWriter, r *http.Request) {
	st := s.licenseStatus()
	if s.store != nil {
		st.UsedHosts = len(s.store.ListHosts())
	}
	writeJSON(w, http.StatusOK, st)
}

// handleLicenseUnsupported answers legacy calls when needed.
func (s *Server) handleLicenseUnsupported(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusNotImplemented, map[string]string{
		"error": Tr(r, "license.not_supported"),
		"code":  "license_not_supported",
	})
}

// licenseStatusResult represents the license status for API responses.
type licenseStatusResult struct {
	State       string `json:"state"`
	DaysLeft    int    `json:"days_left"`
	UsedHosts   int    `json:"used_hosts"`
	MaxHosts    int    `json:"max_hosts"`
	ReadOnly    bool   `json:"read_only"`
	Enforced    bool   `json:"enforced"`
	Vendor      string `json:"vendor,omitempty"`
	InstallID   string `json:"install_id,omitempty"`
	Edition     string `json:"edition,omitempty"`
	Customer    string `json:"customer,omitempty"`
	Serial      string `json:"serial,omitempty"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	BuyURL      string `json:"buy_url,omitempty"`
	UpgradePath string `json:"upgrade_path,omitempty"`
	Error       string `json:"error,omitempty"`
}
