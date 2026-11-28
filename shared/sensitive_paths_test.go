package shared

import "testing"

func TestSensitivePathDenied(t *testing.T) {
	deny := []string{
		"/etc/ssh/ssh_host_ed25519_key", "/etc/ssh/ssh_host_rsa_key", "/etc/kubernetes/admin.conf",
		"/etc/kubernetes/pki/ca.key", "/etc/krb5.keytab", "/srv/http.keytab", "/home/a/.docker/config.json",
		"/home/a/.pgpass", "/root/.my.cnf", "/home/a/.netrc", "/etc/rancher/k3s/k3s.yaml",
		"/etc/shadow", "/home/a/.ssh/authorized_keys", "c:/windows/system32/config/sam",
		"/proc/123/environ", "/etc/ssl/private/site.pem", "/opt/app/keystore.jks",
	}
	for _, p := range deny {
		if !SensitivePathDenied(NormalizeSensitivePath(p)) {
			t.Errorf("not denied: %s", p)
		}
	}
	allow := []string{"/etc/ssh/ssh_host_ed25519_key.pub", "/etc/ssh/sshd_config", "/var/log/syslog", "/etc/kubernetes/manifests/kube-apiserver.yaml", "/etc/hosts"}
	for _, p := range allow {
		if SensitivePathDenied(NormalizeSensitivePath(p)) {
			t.Errorf("wrongly denied: %s", p)
		}
	}
}
