package shared

import (
	"path"
	"strings"
)

// Sensitive-path policy shared by the agent's read-only modules (file_head,
// log/exception scans) and the server's playbook validation, so the two lists
// can no longer drift apart. Paths are matched literally after normalisation
// (lower case, forward slashes, cleaned); symlink resolution is the caller's job.

// sensitivePathSubstrings deny any path containing them.
var sensitivePathSubstrings = []string{
	"/etc/shadow", "/etc/gshadow", "/etc/sudoers", "/etc/master.passwd",
	".ssh/", ".gnupg/", ".aws/", ".kube/config", ".azure/", ".config/gcloud/",
	"/root/.bash_history",
	"/system32/config/sam", "/system32/config/security", "/system32/config/system",
	"/etc/kubernetes/pki/", "/etc/rancher/", "/var/lib/rancher/k3s/server/",
	".docker/config.json",
	"/etc/ssl/private/", "/etc/pki/tls/private/",
}

// sensitiveBaseSuffixes deny files whose base name ends with (or equals) them.
var sensitiveBaseSuffixes = []string{
	".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".keytab", ".ppk",
	"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
}

// sensitiveBaseNames deny files with exactly these base names.
var sensitiveBaseNames = map[string]bool{
	".pgpass": true, ".my.cnf": true, ".netrc": true, "_netrc": true,
	".git-credentials": true, ".npmrc": true, ".pypirc": true,
	"krb5.keytab": true, "credentials": true,
}

// NormalizeSensitivePath lower-cases p, converts back slashes and cleans it.
func NormalizeSensitivePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return strings.ToLower(path.Clean(strings.ReplaceAll(p, "\\", "/")))
}

// SensitivePathDenied reports whether a normalised path names a credential or
// private-key file that read-only tooling must never return.
func SensitivePathDenied(norm string) bool {
	if norm == "" {
		return false
	}
	for _, d := range sensitivePathSubstrings {
		if strings.Contains(norm, d) {
			return true
		}
	}
	base := path.Base(norm)
	if sensitiveBaseNames[base] {
		return true
	}
	for _, suf := range sensitiveBaseSuffixes {
		if strings.HasSuffix(base, suf) {
			return true
		}
	}
	// SSH host private keys: /etc/ssh/ssh_host_<type>_key (the .pub halves are public).
	if strings.HasPrefix(base, "ssh_host_") && strings.HasSuffix(base, "_key") {
		return true
	}
	// Kubernetes component kubeconfigs (admin.conf, kubelet.conf, ...).
	if strings.HasPrefix(norm, "/etc/kubernetes/") && strings.HasSuffix(base, ".conf") {
		return true
	}
	// Process environments carry secrets.
	if strings.HasPrefix(norm, "/proc/") && strings.HasSuffix(norm, "/environ") {
		return true
	}
	return false
}
