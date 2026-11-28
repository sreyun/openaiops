package main

import (
	"strings"
)

type k8sHostIndex struct {
	byName  map[string]*Host
	byIP    map[string]*Host
	byShort map[string]*Host // FQDN 主机名的短名（第一个点之前）→ 主机
}

// buildK8sHostIndex indexes managed hosts for matching K8s nodes. Build it once
// per request: it copies the whole host list.
func (s *Server) buildK8sHostIndex() k8sHostIndex {
	idx := k8sHostIndex{
		byName:  map[string]*Host{},
		byIP:    map[string]*Host{},
		byShort: map[string]*Host{},
	}
	for _, h := range s.store.ListHosts() {
		if h.Hostname != "" {
			name := strings.ToLower(h.Hostname)
			idx.byName[name] = h
			if i := strings.IndexByte(name, '.'); i > 0 {
				if _, dup := idx.byShort[name[:i]]; !dup {
					idx.byShort[name[:i]] = h
				}
			}
		}
		if h.IP != "" {
			idx.byIP[h.IP] = h
		}
	}
	return idx
}

// matchHostForK8sNodeWithIndex finds a managed host by node name or addresses (InternalIP/Hostname).
func (s *Server) matchHostForK8sNodeWithIndex(nodeName string, addrs []string, idx k8sHostIndex) *Host {
	if nodeName != "" {
		ln := strings.ToLower(nodeName)
		if h := idx.byName[ln]; h != nil {
			return h
		}
		// short hostname vs FQDN (either side)：节点是 FQDN、主机是短名 → byName[短名]；
		// 节点是短名、主机是 FQDN → byShort。原来这里每个节点都把全部主机名扫一遍。
		if i := strings.IndexByte(ln, '.'); i > 0 {
			if h := idx.byName[ln[:i]]; h != nil {
				return h
			}
		} else if h := idx.byShort[ln]; h != nil {
			return h
		}
	}
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if h := idx.byIP[a]; h != nil {
			return h
		}
		if h := idx.byName[strings.ToLower(a)]; h != nil {
			return h
		}
	}
	return nil
}

func (s *Server) matchHostForK8sNode(nodeName string, addrs []string) *Host {
	return s.matchHostForK8sNodeWithIndex(nodeName, addrs, s.buildK8sHostIndex())
}

func k8sNodeAddresses(obj map[string]any) (ips []string, hostnames []string) {
	st, _ := obj["status"].(map[string]any)
	if st == nil {
		return nil, nil
	}
	raw, _ := st["addresses"].([]any)
	for _, it := range raw {
		m, _ := it.(map[string]any)
		if m == nil {
			continue
		}
		typ, _ := m["type"].(string)
		addr, _ := m["address"].(string)
		addr = strings.TrimSpace(addr)
		if addr == "" {
			continue
		}
		switch typ {
		case "InternalIP", "ExternalIP":
			ips = append(ips, addr)
		case "Hostname":
			hostnames = append(hostnames, addr)
		}
	}
	return ips, hostnames
}

func (s *Server) enrichK8sNodeRow(it map[string]any, row map[string]any) {
	s.enrichK8sNodeRowWithIndex(it, row, s.buildK8sHostIndex())
}

// enrichK8sNodeRowWithIndex is enrichK8sNodeRow with a prebuilt host index:
// node lists and auto-discovery build it once instead of once per node
// (300 节点 × 5000 主机 ≈ 一次请求 150 万次 map 写入)。
func (s *Server) enrichK8sNodeRowWithIndex(it map[string]any, row map[string]any, idx k8sHostIndex) {
	_, name := k8sMetaName(it)
	ips, hostnames := k8sNodeAddresses(it)
	addrs := append(append([]string{}, ips...), hostnames...)
	if h := s.matchHostForK8sNodeWithIndex(name, addrs, idx); h != nil {
		row["linked_host_id"] = h.ID
		row["linked_host_name"] = h.Hostname
	}
	if len(ips) > 0 {
		row["internal_ip"] = ips[0]
	}
}

func (s *Server) hostIDForK8sNodeName(nodeName string) (string, string) {
	if h := s.matchHostForK8sNode(nodeName, nil); h != nil {
		return h.ID, h.Hostname
	}
	return "", ""
}

func (s *Server) hostIDForK8sNodeNameWithIndex(nodeName string, idx k8sHostIndex) (string, string) {
	if h := s.matchHostForK8sNodeWithIndex(nodeName, nil, idx); h != nil {
		return h.ID, h.Hostname
	}
	return "", ""
}
