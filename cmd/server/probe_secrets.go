package main

import "net/http"

// 探测类配置（API 业务监控 / 合成事务 / 指标抓取 / 高级拨测）里的请求头与请求体，
// 装的是访问生产业务接口与 exporter 的静态凭据：Authorization、X-API-Key、公共体里的
// appId/token/sign、事务初始变量里的静态密钥。它们落盘时是加密的（crypto.go），但读接口
// 全是 GET——routeAllowed 对 viewer 放行——此前原样回显，只读账号就能把凭据整套拿走。
//
// 口径：operator 及以上是这些配置的编辑者（写接口本就要求 operator+），照常看到明文供
// 表单回填；viewer 只看到打码值（头名保留、值打码，请求体打码）。viewer 没有写权限，
// 不存在「打码值被提交回去覆盖真值」的问题。GET /config 与诊断包一律打码（界面不从那里读）。

// probeSecretsVisible reports whether the caller may read probe credentials in clear.
func (s *Server) probeSecretsVisible(r *http.Request) bool {
	u, ok := s.currentUser(r)
	return ok && roleRank(u.Role) >= roleRank(RoleOperator)
}

// maskHeaderValues returns a copy of h with every value masked (names kept).
func maskHeaderValues(h map[string]string) map[string]string {
	if len(h) == 0 {
		return h
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = maskSecret(v)
	}
	return out
}

// maskStringValues masks every value of a string map (transaction variables).
func maskStringValues(m map[string]string) map[string]string { return maskHeaderValues(m) }

// maskAPIStepsSecrets returns a copy of steps with headers and bodies masked.
func maskAPIStepsSecrets(steps []APIStep) []APIStep {
	if steps == nil {
		return nil
	}
	out := make([]APIStep, len(steps))
	for i, st := range steps {
		out[i] = st
		out[i].Headers = maskHeaderValues(st.Headers)
		out[i].Body = maskSecret(st.Body)
	}
	return out
}

// deepCopyAPITransactions deep-copies transactions (vars, steps, step headers and
// extract maps) so ConfigStore.save can encrypt the copy without touching the
// live plaintext config.
func deepCopyAPITransactions(in []APITransaction) []APITransaction {
	out := make([]APITransaction, len(in))
	for i, t := range in {
		out[i] = t
		out[i].Vars = copyStringMap(t.Vars)
		if t.Steps != nil {
			steps := make([]APIStep, len(t.Steps))
			for j, st := range t.Steps {
				steps[j] = st
				steps[j].Headers = copyStringMap(st.Headers)
				steps[j].Extract = copyStringMap(st.Extract)
			}
			out[i].Steps = steps
		}
	}
	return out
}

func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// maskProbeConfigSecrets masks the credentials of every probe-type section of a
// config snapshot (GET /config, support bundle). Each section is replaced by a
// fresh copy: the snapshot shares its slices and maps with the live config.
func maskProbeConfigSecrets(c *ServerConfig) {
	if len(c.APISystems) > 0 {
		systems := deepCopyAPISystems(c.APISystems)
		for i := range systems {
			systems[i].CommonHeaders = maskHeaderValues(systems[i].CommonHeaders)
			systems[i].CommonBody = maskSecret(systems[i].CommonBody)
			for j := range systems[i].Endpoints {
				systems[i].Endpoints[j].Headers = maskHeaderValues(systems[i].Endpoints[j].Headers)
				systems[i].Endpoints[j].Body = maskSecret(systems[i].Endpoints[j].Body)
			}
		}
		c.APISystems = systems
	}
	if len(c.APITransactions) > 0 {
		txns := make([]APITransaction, len(c.APITransactions))
		for i, t := range c.APITransactions {
			txns[i] = t
			txns[i].Vars = maskStringValues(t.Vars)
			txns[i].Steps = maskAPIStepsSecrets(t.Steps)
		}
		c.APITransactions = txns
	}
	if len(c.ScrapeTargets) > 0 {
		targets := deepCopyScrapeTargets(c.ScrapeTargets)
		for i := range targets {
			targets[i].Headers = maskHeaderValues(targets[i].Headers)
		}
		c.ScrapeTargets = targets
	}
	if len(c.Checks) > 0 {
		checks := make([]CustomCheck, len(c.Checks))
		for i, ck := range c.Checks {
			checks[i] = ck
			checks[i].Headers = maskHeaderValues(ck.Headers)
			checks[i].Body = maskSecret(ck.Body)
		}
		c.Checks = checks
	}
}
