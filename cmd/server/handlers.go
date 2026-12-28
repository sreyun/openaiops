package main

import (
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

//go:embed all:web
var webFS embed.FS

// Server wires the store, the operator-editable config and the notifier to
// HTTP handlers.
type Server struct {
	demo      *demoAccount // demo mode account (nil = off), see demo_mode.go
	store     *Store
	cfg       *ConfigStore
	notifier  *Notifier
	auth      *Auth
	checks    *checkRunner
	apimon    *apiRunner          // API 性能监控：按业务系统批量探测接口
	scrapes   *scrapeManager      // 指标抓取（agentless exporter 摄入 Prometheus 生态）
	promrules *promRuleManager    // 指标告警规则（PromQL）
	term      *termManager        // remote terminal relay
	desk      *deskManager        // web remote desktop (agent screen stream)
	forward   *forwardManager     // port forwarding relay (TCP + HTTP proxy)
	emailMgr  *emailManager       // verification codes + reset tokens
	playbooks *playbookManager    // automation playbooks + execution history
	inspect   *hostInspectManager // deep host inspect batches (host_inspect)
	push      *pushHub            // P3-1: WebSocket push hub for real-time updates
	// --- SRE workflow layer ---
	incidents    *incidentManager         // incident hub (alert/SLO/manual)
	faults       *platformFaultManager    // 平台自身故障归口（见 self_fault.go）
	remediation  *remediationManager      // closed-loop auto-remediation
	slos         *sloManager              // SLO + error budgets
	distProbes   *distProbeManager        // 分布式多点探测（迭代 D）
	autoTopo     autoTopoCache            // 拓扑自动发现结果的短时缓存（零值可用）
	tickets      *ticketManager           // work orders
	oncall       *onCallManager           // on-call escalation pages
	changes      *changeManager           // change records
	logs         *logStore                // aggregated agent logs
	hw           *hardwareStore           // latest Redfish snapshots per host (feeds hardware alerts)
	hv           *hypervStore             // latest Hyper-V guest inventory per host (feeds VM alerts)
	snmp         *snmpStore               // latest SNMP device snapshots per host (feeds SNMP alerts)
	nf           *nfStore                 // per-host NetFlow window stats + baseline (feeds traffic-anomaly alerts)
	ai           *aiManager               // AI inspection + diagnosis
	vm           *vmWriter                // optional VictoriaMetrics remote-write
	messages     *messageHub              // unified notification center (SRE/alert/AI feed)
	distDir      string                   // directory of downloadable agent binaries + plugins.zip
	pg           *pgStore                 // PostgreSQL persistence (optional, for pgvector/RAG)
	sreyun       *SreyunCore              // Sreyun Agent (autonomous SRE agent)
	mcpClients   *MCPClientManager        // external MCP Servers bridged into Sreyun tools
	mcpGuard     *mcpAccessGuard          // MCP server：鉴权失败限流 + SSE 并发上限（懒初始化，见 mcpAccess）
	aiStats      *aiStatsHub              // AI 调用观测（延迟/失败率/粗估 token，管理页仪表）
	aiGov        *aiGovHub                // AI 治理：配额 + 写工具审计
	assistStore  *assistStore             // Assist 服务端原文（反馈防投毒）
	hostSec      *hostSecurityManager     // 主机安全扫描结果
	webSec       *webScanManager          // Web Nuclei 扫描结果
	feeds        *feedManager             // 威胁情报/模板库更新（Nuclei 模板、sqlmap 特征等）
	sqlChanges   *sqlChangeRequestManager // SQL DDL approval tickets
	sqlHistory   *sqlQueryHistoryManager  // per-user SQL workbench history (full SQL)
	sqlSlow      *slowSQLManager          // multi-DB slow SQL digests + advice
	secFindings  *securityFindingManager  // security finding lifecycle states
	agentUpdates *agentUpdateManager      // fleet agent binary update jobs
	cicdWatcher  *cicdFailureWatcher      // CI/CD failed-run alert / auto-incident state
	// --- AI 记忆异步写入通道 ---
	memoryCh  chan memoryJob // 异步记忆写入队列
	memorySem chan struct{}  // Embedding API 并发信号量（最多 3 并发）
	memoryWg  sync.WaitGroup // 等待 worker 排空
	// pgLifecycleOnce guards startPGLifecycle (retention / backups / SLA / key rotation).
	pgLifecycleOnce sync.Once
}

func NewServer(store *Store, cfg *ConfigStore, notifier *Notifier, distDir string, selfAddr string) *Server {
	s := &Server{
		store: store, cfg: cfg, notifier: notifier, distDir: distDir,
		auth:         NewAuth(cfg),
		checks:       newCheckRunner(cfg, store, notifier, selfAddr),
		term:         newTermManager(),
		desk:         newDeskManager(),
		forward:      newForwardManager(cfg),
		emailMgr:     newEmailManager(),
		playbooks:    newPlaybookManager(cfg),
		inspect:      newHostInspectManager(),
		push:         newPushHub(),
		agentUpdates: newAgentUpdateManager(),
		cicdWatcher:  newCICDFailureWatcher(),
		incidents:    newIncidentManager(),
		faults:       newPlatformFaultManager(),
		remediation:  newRemediationManager(cfg),
		slos:         newSLOManager(cfg),
		distProbes:   newDistProbeManager(),
		tickets:      newTicketManager(),
		oncall:       newOnCallManager(),
		changes:      newChangeManager(),
		logs:         newLogStore(),
		hw:           newHardwareStore(),
		hv:           newHypervStore(),
		snmp:         newSNMPStore(),
		nf:           newNFStore(),
		ai:           newAIManager(cfg),
		vm:           newVMWriter(cfg),
		messages:     newMessageHub(),
		aiStats:      newAIStatsHub(),
		assistStore:  newAssistStore(),
		aiGov:        newAIGovHub(),
		sqlChanges:   newSQLChangeRequestManager(),
	}
	s.checks.vm = s.vm                                            // 拨测结果持久化到 VM（重启后仍可查历史趋势）
	s.apimon = newAPIRunner(s.checks, cfg, store, notifier, s.vm) // API 性能监控（复用高级探测引擎）
	s.scrapes = newScrapeManager(cfg, s.vm)                       // 指标抓取：agentless 抓 exporter → VM
	s.promrules = newPromRuleManager(cfg, s.vm, notifier, store)  // 指标告警规则：PromQL → pushChannels → incident/AI
	s.wireSRE()
	// Restore persisted TCP forward rules (recreate listeners)
	s.forward.restoreRules(s)
	// Sreyun Agent 引擎是统一「AI 对话」的后端：无条件初始化（仅注册工具定义，很轻）。
	// 能否真正对话由请求时的 AI 配置（cfg.Enabled）决定——见 handleSreyunChat，
	// 未启用时优雅返回提示而非 503。此前 gated on SreyunEnabled&&Enabled 且仅在启动时
	// 判断，导致"配置完模型点 AI 对话仍 503"（s.sreyun 为 nil）。
	s.mcpClients = newMCPClientManager()
	_ = s.mcpClients.Reload(cfg.AIConfig().MCPClientsJSON)
	s.sreyun = newSreyunCore(s)
	secDir := cfg.securityDataDir()
	s.hostSec = newHostSecurityManager(secDir)
	cfg.migrateWebSecurityDefaultsOnce()
	cfg.migrateMySQLSlowSQLDefaultsOnce()
	s.webSec = newWebScanManager(secDir, cfg.WebSecurity().ScanConcurrency)
	s.feeds = newFeedManager(filepath.Join(secDir, "feeds"))
	s.feeds.onUpdated = s.reloadSQLErrorSignatures
	s.reloadSQLErrorSignatures()
	s.sqlHistory = newSQLQueryHistoryManager(secDir)
	s.sqlSlow = newSlowSQLManager(filepath.Join(secDir, "sql_slow"))
	s.secFindings = newSecurityFindingManager(secDir)
	if s.aiGov != nil {
		s.aiGov.load(filepath.Join(secDir, "ai_tool_audit.json"))
		s.aiGov.onRecord = func(e aiToolAuditEntry) {
			s.exportAIToolAuditEntry(e)
		}
	}
	s.startHostSecurityScheduler()
	s.startWebSecurityScheduler()
	s.startSecurityFeedScheduler()
	s.startSlowSQLScheduler()
	// AI 记忆异步写入 worker pool：3 个 worker，并发上限 3
	s.memoryCh = make(chan memoryJob, 100)
	s.memorySem = make(chan struct{}, 3)
	s.startMemoryWorkers()
	// 记忆生命周期 / 数据保留清理 / 定时备份 / 工单 SLA / 密钥轮换都依赖 PG，但
	// NewServer 时 s.pg 还没绑定（main 先 NewServer 再 bindPG），原先写在这里的
	// `if s.pg != nil` 永远为假——生产环境里它们一个都没启动过。改由 bindPG 末尾
	// 的 startPGLifecycle 拉起。
	return s
}

// pgLifecycleStart is the body startPGLifecycle runs (once). Tests swap it to
// observe the wiring without starting real background loops.
var pgLifecycleStart = (*Server).runPGLifecycle

// startPGLifecycle starts every PG-dependent background job exactly once. It is
// called from bindPG, the only place s.pg is assigned.
func (s *Server) startPGLifecycle() {
	if s == nil || s.pg == nil {
		return
	}
	s.pgLifecycleOnce.Do(func() { pgLifecycleStart(s) })
}

func (s *Server) runPGLifecycle() {
	// Schedulers own their tickers; start them before the (possibly long) first
	// retention pass so a slow cleanup on a large database cannot delay them.
	s.startBackupScheduler()
	s.startTicketSLAWatcher()
	// Scheduled key rotation writes the new primary key ONLY to the key store
	// file. When that file sits in the working directory (no AIOPS_SECRET_KEY_STORE
	// / AIOPS_DATA_DIR — e.g. /app in the shipped image, outside the /app/data
	// volume), recreating the container after an unattended rotation would lose
	// the key and with it every encrypted config secret. Rotate on a schedule
	// only when the operator has pointed the store at an explicit location.
	if secretKeyStoreExplicit() {
		s.startSecretRotateScheduler()
	} else {
		slog.Info("定时轮换配置加密密钥未启用：密钥库位于工作目录，容器重建可能丢失新密钥；如需定时轮换请设置 AIOPS_SECRET_KEY_STORE 或 AIOPS_DATA_DIR 到持久化目录",
			"key_store", secretKeyStorePath())
	}
	go superviseLoop("pg-retention", s.runPGRetentionLoop)
}

// secretKeyStoreExplicit reports whether the config-encryption key store was
// placed explicitly (and therefore deliberately on persistent storage).
func secretKeyStoreExplicit() bool {
	return strings.TrimSpace(os.Getenv("AIOPS_SECRET_KEY_STORE")) != "" ||
		strings.TrimSpace(os.Getenv("AIOPS_DATA_DIR")) != ""
}

// runPGRetentionLoop applies memory lifecycle + data retention immediately and
// then every 24h. Retention values are re-read from config on every pass.
func (s *Server) runPGRetentionLoop() {
	pass := func() {
		s.pg.decayOldMemories()
		s.pg.cleanupExpiredMemories()
		s.pg.capMemoriesByKind(2000) // 每种 kind 最多 2000 条
		if n := s.pg.archiveStaleSkills(); n > 0 {
			slog.Info("已归档低质/过时技能", "count", n)
		}
		s.pg.cleanupFlowRecords() // 清理过期 Flow 记录
		ret := s.cfg.Retention()
		s.pg.cleanupContentAudit(ret.ContentAuditDays)
		s.pg.cleanupAuditAndEvents(ret.AuditDays)
		s.pg.cleanupAlertHistory(ret.AlertHistoryDays)
		s.pg.cleanupOldFlowPartitions(ret.NetFlowMonths)
		s.pg.cleanupAICallEvents(ret.AICallDays)
		s.pg.cleanupOpsHistory(ret.OpsHistoryDays)
		s.pg.cleanupAIToolAudit(ret.AuditDays)
	}
	pass() // 启动后立即执行一次
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		pass()
		// 自进化：默认仍提炼技能；开启 SelfEvolveEnabled 时额外写成长日记并做完整维护。
		if s.cfg.AIConfig().SelfEvolveEnabled {
			s.maybeRunScheduledSelfEvolve()
		} else {
			_, _ = s.distillSkills(14)
		}
	}
}

// Routes builds the HTTP handler using Go 1.22 method+path patterns.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/agent/register", s.handleRegister)
	mux.HandleFunc("POST /api/v1/agent/report", s.handleReport)
	// terminal auth: secondary password + protocol agreement
	mux.HandleFunc("GET /api/user/terminal-password/status", s.handleTerminalPasswordStatus)
	mux.HandleFunc("POST /api/user/terminal-password/set", s.handleTerminalPasswordSet)
	mux.HandleFunc("POST /api/user/terminal-password/verify", s.handleTerminalPasswordVerify)
	// remote terminal: browser WebSocket (auth) + agent reverse streams (token)
	mux.HandleFunc("GET /api/v1/hosts/{id}/terminal", s.handleTerminal)
	mux.HandleFunc("GET /api/v1/hosts/{id}/remote-preflight", s.handleRemotePreflight)
	mux.HandleFunc("GET /api/v1/agent/terminal/wait", s.handleAgentTermWait)
	mux.HandleFunc("GET /api/v1/agent/terminal/rx", s.handleAgentTermRx)
	mux.HandleFunc("GET /api/v1/agent/terminal/alive", s.handleAgentTermAlive)
	mux.HandleFunc("POST /api/v1/agent/terminal/tx", s.handleAgentTermTx)
	mux.HandleFunc("GET /api/v1/hosts", s.handleHosts)
	mux.HandleFunc("GET /api/v1/agent-dist/manifest", s.handleAgentDistManifest)
	mux.HandleFunc("POST /api/v1/agents/update", s.handleAgentUpdateStart)
	mux.HandleFunc("GET /api/v1/agents/update/jobs", s.handleAgentUpdateJobs)
	mux.HandleFunc("GET /api/v1/agents/update/jobs/{id}", s.handleAgentUpdateJob)
	// 取证：在目标主机上跑一条只读命令，把升级助手的 result/log/计划任务结果取回来。
	mux.HandleFunc("POST /api/v1/agents/update/evidence", s.handleAgentUpdateEvidence)
	mux.HandleFunc("GET /api/v1/agents/auto-update-policy", s.handleAgentAutoUpdatePolicyGet)
	mux.HandleFunc("POST /api/v1/agents/auto-update-policy", s.handleAgentAutoUpdatePolicySet)
	mux.HandleFunc("GET /api/v1/agents/auto-update-status", s.handleAgentAutoUpdateStatusGet)
	// 平台自身故障：与主机故障同一条闭环，只是主体是平台自己（见 self_fault.go）。
	mux.HandleFunc("GET /api/v1/platform/faults", s.handlePlatformFaults)
	mux.HandleFunc("GET /api/v1/resources/search", s.handleResourceSearch)
	mux.HandleFunc("GET /api/v1/hosts/{id}/metrics", s.handleHostMetrics)
	mux.HandleFunc("GET /api/v1/hosts/{id}/history", s.handleHostHistory)
	mux.HandleFunc("POST /api/v1/hosts/{id}/category", s.handleSetCategory)
	mux.HandleFunc("POST /api/v1/hosts/{id}/folder", s.handleSetHostFolder)
	mux.HandleFunc("POST /api/v1/hosts/folder/batch", s.handleSetHostFolderBatch)
	mux.HandleFunc("POST /api/v1/hosts/{id}/desktop", s.handleOpenDesktop)
	mux.HandleFunc("GET /api/v1/hosts/{id}/desktop/ws", s.handleDesktopWS)
	mux.HandleFunc("GET /api/v1/agent/desktop/wait", s.handleAgentDeskWait)
	mux.HandleFunc("GET /api/v1/agent/desktop/rx", s.handleAgentDeskRx)
	mux.HandleFunc("POST /api/v1/agent/desktop/tx", s.handleAgentDeskTx)
	mux.HandleFunc("GET /api/v1/desktop/sessions", s.handleListDesktopSessions)
	mux.HandleFunc("GET /api/v1/desktop/sessions/{id}/replay", s.handleDesktopReplay)
	mux.HandleFunc("GET /api/v1/resource-notes", s.handleGetResourceNotes)
	mux.HandleFunc("PUT /api/v1/resource-notes/{key}", s.handlePutResourceNote)
	mux.HandleFunc("GET /api/v1/host-folders", s.handleGetHostFolders)
	mux.HandleFunc("PUT /api/v1/host-folders", s.handlePutHostFolders)
	mux.HandleFunc("POST /api/v1/host-folders", s.handlePostHostFolder)
	mux.HandleFunc("PATCH /api/v1/host-folders/{id}", s.handlePatchHostFolder)
	mux.HandleFunc("DELETE /api/v1/host-folders/{id}", s.handleDeleteHostFolder)
	mux.HandleFunc("DELETE /api/v1/hosts/{id}", s.handleDeleteHost)
	// 重复主机（Agent 重装导致同一台机器出现多条记录）识别与清理
	mux.HandleFunc("GET /api/v1/hosts/duplicates", s.handleHostDuplicates)
	mux.HandleFunc("POST /api/v1/hosts/duplicates/cleanup", s.handleCleanupDuplicates)
	mux.HandleFunc("GET /api/v1/alerts", s.handleAlerts)
	mux.HandleFunc("GET /api/v1/alerts/summary", s.handleAlertsSummary) // 计数不拉行（alerts_page.go 分页契约）
	mux.HandleFunc("GET /api/v1/alerts/history", s.handleAlertHistory)
	mux.HandleFunc("POST /api/v1/alerts/ack", s.handleAlertAck)
	mux.HandleFunc("POST /api/v1/alerts/silence", s.handleAlertSilence)
	mux.HandleFunc("GET /api/v1/alerts/governance", s.handleGetGovernance)
	mux.HandleFunc("POST /api/v1/alerts/governance", s.handleSetGovernance)
	mux.HandleFunc("POST /api/v1/alerts/clear", s.handleAlertClear)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)
	mux.HandleFunc("GET /api/v1/activity", s.handleActivity)
	mux.HandleFunc("GET /api/v1/summary", s.handleSummary)
	mux.HandleFunc("GET /api/v1/weather", s.handleWeather)
	mux.HandleFunc("GET /api/v1/config", s.handleGetConfig)
	mux.HandleFunc("POST /api/v1/config", s.handleSetConfig)
	mux.HandleFunc("POST /api/v1/config/test", s.handleTestConfig)
	mux.HandleFunc("GET /api/v1/config/threshold-presets", s.handleThresholdPresets)
	mux.HandleFunc("POST /api/v1/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/login/sms-code", s.handleLoginSMSCode)
	mux.HandleFunc("POST /api/v1/logout", s.handleLogout)
	mux.HandleFunc("GET /api/v1/me", s.handleMe)
	mux.HandleFunc("POST /api/v1/profile", s.handleSetProfile)
	mux.HandleFunc("POST /api/v1/password", s.handleSetPassword)
	mux.HandleFunc("POST /api/v1/account/init", s.handleAccountInit)
	mux.HandleFunc("POST /api/v1/mfa/setup", s.handleMFASetup)
	mux.HandleFunc("POST /api/v1/mfa/enable", s.handleMFAEnable)
	mux.HandleFunc("POST /api/v1/mfa/disable", s.handleMFADisable)
	mux.HandleFunc("POST /api/v1/mfa/unbind-via-email", s.handleMFAUnbindViaEmail)
	mux.HandleFunc("GET /api/v1/mfa/global", s.handleMFAGlobalGet)
	mux.HandleFunc("POST /api/v1/mfa/global", s.handleMFAGlobalSet)
	// Account recovery: public endpoints (no session required)
	// New dual-verification flow (email code + optional MFA TOTP)
	mux.HandleFunc("POST /api/v1/account/recover-send-code", s.handleRecoverSendCode)
	mux.HandleFunc("POST /api/v1/account/recover-verify", s.handleRecoverVerify)
	mux.HandleFunc("POST /api/v1/account/recover-verify-mfa", s.handleRecoverVerifyMFA)
	// Legacy/backward-compat endpoints
	mux.HandleFunc("POST /api/v1/account/recover-username", s.handleRecoverUsername)
	mux.HandleFunc("POST /api/v1/account/send-reset-code", s.handleSendResetCode)
	mux.HandleFunc("POST /api/v1/account/reset-password", s.handleResetPassword)
	// user management (RBAC; admin-only, enforced by routeAllowed)
	mux.HandleFunc("GET /api/v1/users", s.handleListUsers)
	mux.HandleFunc("POST /api/v1/users", s.handleCreateUser)
	mux.HandleFunc("POST /api/v1/users/{username}", s.handleUpdateUser)
	mux.HandleFunc("DELETE /api/v1/users/{username}", s.handleDeleteUser)
	mux.HandleFunc("POST /api/v1/users/{username}/reset-password", s.handleResetUserPassword)
	mux.HandleFunc("POST /api/v1/users/{username}/reset-mfa", s.handleResetUserMFA)
	// 用户目录（viewer+）：工单指派等场景，不含敏感字段
	mux.HandleFunc("GET /api/v1/directory/users", s.handleDirectoryUsers)
	mux.HandleFunc("GET /api/v1/checks", s.handleGetChecks)
	mux.HandleFunc("POST /api/v1/checks", s.handleUpsertCheck)
	mux.HandleFunc("POST /api/v1/checks/{id}/run", s.handleRunCheck)
	mux.HandleFunc("GET /api/v1/checks/{id}/history", s.handleCheckHistory)
	mux.HandleFunc("DELETE /api/v1/checks/{id}", s.handleDeleteCheck)
	// API 性能监控：业务系统 + 接口批量监控
	mux.HandleFunc("GET /api/v1/apimon/systems", s.handleAPIMonOverview)
	mux.HandleFunc("POST /api/v1/apimon/systems", s.handleUpsertAPISystem)
	mux.HandleFunc("POST /api/v1/apimon/systems/{id}/run", s.handleRunAPISystem)
	mux.HandleFunc("DELETE /api/v1/apimon/systems/{id}", s.handleDeleteAPISystem)
	mux.HandleFunc("POST /api/v1/apimon/systems/{id}/maintenance", s.handleAPISystemMaint)
	mux.HandleFunc("GET /api/v1/apimon/endpoints/{id}/history", s.handleAPIEndpointHistory)
	mux.HandleFunc("GET /api/v1/apimon/transactions", s.handleAPITxnOverview)
	mux.HandleFunc("POST /api/v1/apimon/transactions", s.handleUpsertAPITransaction)
	mux.HandleFunc("DELETE /api/v1/apimon/transactions/{id}", s.handleDeleteAPITransaction)
	mux.HandleFunc("POST /api/v1/apimon/transactions/{id}/run", s.handleRunAPITransaction)
	mux.HandleFunc("GET /api/v1/apimon/distributed", s.handleDistStatus)
	mux.HandleFunc("POST /api/v1/apimon/import-openapi", s.handleImportOpenAPI)
	mux.HandleFunc("POST /api/v1/apimon/fetch-openapi", s.handleFetchOpenAPI)
	mux.HandleFunc("GET /api/v1/apimon/sla", s.handleSLAReport)
	mux.HandleFunc("GET /api/v1/scrape-targets", s.handleScrapeTargets)
	mux.HandleFunc("POST /api/v1/scrape-targets", s.handleUpsertScrapeTarget)
	mux.HandleFunc("DELETE /api/v1/scrape-targets/{id}", s.handleDeleteScrapeTarget)
	mux.HandleFunc("POST /api/v1/scrape-targets/{id}/run", s.handleRunScrapeTarget)
	mux.HandleFunc("GET /api/v1/prom/write-config", s.handleGetPromWrite)
	mux.HandleFunc("POST /api/v1/prom/write-config", s.handleSetPromWriteToken)
	mux.HandleFunc("POST /api/v1/prom/write", s.handlePromRemoteWrite)
	mux.HandleFunc("GET /api/v1/prom-rules", s.handleListPromRules)
	mux.HandleFunc("POST /api/v1/prom-rules", s.handleUpsertPromRule)
	mux.HandleFunc("DELETE /api/v1/prom-rules/{id}", s.handleDeletePromRule)
	mux.HandleFunc("POST /api/v1/prom-rules/test", s.handleTestPromRule)
	// 仪表盘：自定义 + 导入 Grafana，面板查询走 VM
	mux.HandleFunc("GET /api/v1/dashboards", s.handleListDashboards)
	mux.HandleFunc("POST /api/v1/dashboards", s.handleUpsertDashboard)
	mux.HandleFunc("GET /api/v1/dashboards/assets/{dashID}/{name}", s.handleGetDashboardAsset)
	mux.HandleFunc("GET /api/v1/dashboards/{id}", s.handleGetDashboard)
	mux.HandleFunc("DELETE /api/v1/dashboards/{id}", s.handleDeleteDashboard)
	mux.HandleFunc("POST /api/v1/dashboards/{id}/assets", s.handleUploadDashboardAsset)
	mux.HandleFunc("POST /api/v1/dashboards/query", s.handleDashboardQuery)
	mux.HandleFunc("POST /api/v1/dashboards/query-forecast", s.handleDashboardQueryForecast)
	mux.HandleFunc("POST /api/v1/metrics/forecast", s.handleMetricsForecast)
	mux.HandleFunc("POST /api/v1/dashboards/query-instant", s.handleDashboardQueryInstant)
	mux.HandleFunc("POST /api/v1/dashboards/query-logs", s.handleDashboardQueryLogs)
	mux.HandleFunc("POST /api/v1/dashboards/query-sql", s.handleDashboardQuerySQL)
	mux.HandleFunc("POST /api/v1/dashboards/var-values", s.handleDashboardVarValues)
	mux.HandleFunc("POST /api/v1/dashboards/import-grafana", s.handleImportGrafana)
	// 仪表盘 AI 闭环：自然语言生成 / 按事件生成分析看板 / 实时摘要 / 研判转工单
	mux.HandleFunc("POST /api/v1/dashboards/ai-create", s.requirePro("AI 自动生成看板", s.handleAICreateDashboard))
	// 使用 ai/jobs（多一段字面量），避免与 {id}/digest 在 ServeMux 下交叉冲突
	mux.HandleFunc("GET /api/v1/dashboards/ai/jobs/{id}", s.handleGetDashboardAIJob)
	mux.HandleFunc("POST /api/v1/dashboards/ai-from-incident", s.handleAIDashboardFromIncident)
	mux.HandleFunc("GET /api/v1/dashboards/{id}/digest", s.handleDashboardDigest)
	mux.HandleFunc("POST /api/v1/dashboards/{id}/ai-ticket", s.handleDashboardAITicket)
	mux.HandleFunc("POST /api/v1/dashboards/{id}/ai-apply", s.handleApplyDashOptimize)
	mux.HandleFunc("GET /api/v1/apimon/systems/{id}/hosts", s.handleAPISystemHosts)
	mux.HandleFunc("POST /api/v1/agent/probe-results", s.handleProbeResults)
	// Playbooks (automation)
	mux.HandleFunc("GET /api/v1/playbooks", s.handleListPlaybooks)
	mux.HandleFunc("POST /api/v1/playbooks", s.handleUpsertPlaybook)
	mux.HandleFunc("GET /api/v1/playbooks/packs", s.handleListPlaybookPacks)
	mux.HandleFunc("POST /api/v1/playbooks/packs/import", s.handleImportPlaybookPacks)
	mux.HandleFunc("DELETE /api/v1/playbooks/{id}", s.handleDeletePlaybook)
	mux.HandleFunc("GET /api/v1/playbooks/{id}/revisions", s.handleListPlaybookRevisions)
	mux.HandleFunc("GET /api/v1/playbooks/{id}/revisions/diff", s.handleDiffPlaybookRevisions)
	mux.HandleFunc("POST /api/v1/playbooks/{id}/revisions/{rev}/restore", s.handleRestorePlaybookRevision)
	mux.HandleFunc("GET /api/v1/playbooks/{id}/preflight", s.handlePlaybookPreflight)
	mux.HandleFunc("POST /api/v1/playbooks/{id}/execute", s.requirePro("自动化编排剧本执行", s.handleExecutePlaybook))
	mux.HandleFunc("GET /api/v1/playbooks/executions", s.handleListExecutions)
	// 使用 executions/by-id（多一段字面量），避免与 {id}/preflight 在 ServeMux 下交叉冲突
	mux.HandleFunc("GET /api/v1/playbooks/executions/by-id/{id}", s.handleGetExecution)
	mux.HandleFunc("POST /api/v1/playbooks/executions/by-id/{id}/approve", s.handleApprovePlaybookExecution)
	mux.HandleFunc("POST /api/v1/playbooks/executions/by-id/{id}/reject", s.handleRejectPlaybookExecution)
	mux.HandleFunc("POST /api/v1/playbooks/executions/by-id/{id}/cancel", s.handleCancelPlaybookExecution)
	// Host deep inspect (linux_inspect-style, agent module host_inspect)
	mux.HandleFunc("GET /api/v1/host-inspect", s.handleListHostInspect)
	mux.HandleFunc("GET /api/v1/host-inspect/compare", s.handleCompareHostInspect)
	mux.HandleFunc("GET /api/v1/host-inspect/{id}", s.handleGetHostInspect)
	mux.HandleFunc("POST /api/v1/host-inspect/run", s.handleRunHostInspect)
	// SRE workflow: incidents / auto-remediation / SLOs / work orders
	mux.HandleFunc("GET /api/v1/sre/overview", s.handleSREOverview)
	mux.HandleFunc("GET /api/v1/incidents", s.handleListIncidents)
	mux.HandleFunc("POST /api/v1/incidents", s.handleCreateIncident)
	mux.HandleFunc("GET /api/v1/incidents/{id}", s.handleGetIncident)
	mux.HandleFunc("POST /api/v1/incidents/{id}/ack", s.handleAckIncident)
	mux.HandleFunc("POST /api/v1/incidents/{id}/resolve", s.handleResolveIncident)
	mux.HandleFunc("POST /api/v1/incidents/{id}/comment", s.handleCommentIncident)
	mux.HandleFunc("POST /api/v1/incidents/{id}/ticket", s.handleEscalateIncident)
	mux.HandleFunc("GET /api/v1/remediation/rules", s.handleListRemediationRules)
	mux.HandleFunc("POST /api/v1/remediation/rules", s.handleUpsertRemediationRule)
	mux.HandleFunc("DELETE /api/v1/remediation/rules/{id}", s.handleDeleteRemediationRule)
	mux.HandleFunc("GET /api/v1/remediation/runs", s.handleListRemediationRuns)
	mux.HandleFunc("POST /api/v1/remediation/runs/{id}/approve", s.handleApproveRemediation)
	mux.HandleFunc("POST /api/v1/remediation/runs/{id}/reject", s.handleRejectRemediation)
	mux.HandleFunc("POST /api/v1/incidents/{id}/remediation-propose", s.handleProposeRemediation) // L4：事件剧本草稿→待审批
	mux.HandleFunc("GET /api/v1/incidents/{id}/loop", s.handleGetIncidentLoop)
	mux.HandleFunc("POST /api/v1/incidents/{id}/loop/{action}", s.handleIncidentLoopAction)
	mux.HandleFunc("GET /api/v1/incidents/{id}/case-export", s.handleIncidentCaseExport)
	mux.HandleFunc("GET /api/v1/sre/effect", s.handleSREEffect)
	mux.HandleFunc("GET /api/v1/services", s.handleListBusinessServices)
	mux.HandleFunc("POST /api/v1/services", s.handleUpsertBusinessService)
	mux.HandleFunc("DELETE /api/v1/services/{id}", s.handleDeleteBusinessService)
	mux.HandleFunc("GET /api/v1/services/{id}/impact", s.handleBusinessServiceImpact)
	mux.HandleFunc("GET /api/v1/changes/{id}/impact", s.handleChangeImpact)
	mux.HandleFunc("GET /api/v1/changes/{id}/blast-radius", s.handleChangeImpact) // alias: 爆炸半径预估
	mux.HandleFunc("GET /api/v1/topology/edges", s.handleListTopologyEdges)
	mux.HandleFunc("POST /api/v1/topology/edges", s.handleUpsertTopologyEdge)
	mux.HandleFunc("DELETE /api/v1/topology/edges/{id}", s.handleDeleteTopologyEdge)
	mux.HandleFunc("GET /api/v1/topology/auto-discover", s.handleDiscoverAutoTopology)
	mux.HandleFunc("POST /api/v1/topology/auto-discover", s.handleDiscoverAutoTopology)
	mux.HandleFunc("GET /api/v1/topology/rca", s.handleTopologyRCA)
	mux.HandleFunc("GET /api/v1/slos", s.handleListSLOs)
	mux.HandleFunc("POST /api/v1/slos", s.handleUpsertSLO)
	mux.HandleFunc("DELETE /api/v1/slos/{id}", s.handleDeleteSLO)
	mux.HandleFunc("GET /api/v1/slos/{id}/trend", s.handleSLOTrend)
	mux.HandleFunc("GET /api/v1/tickets", s.handleListTickets)
	mux.HandleFunc("POST /api/v1/tickets", s.handleCreateTicket)
	mux.HandleFunc("GET /api/v1/tickets/sla", s.handleGetTicketSLA)
	mux.HandleFunc("POST /api/v1/tickets/sla", s.handleSetTicketSLA)
	mux.HandleFunc("GET /api/v1/tickets/sla/breaches", s.handleTicketSLABreaches)
	mux.HandleFunc("GET /api/v1/tickets/{id}", s.handleGetTicket)
	mux.HandleFunc("POST /api/v1/tickets/{id}/link", s.handleTicketLink)
	mux.HandleFunc("GET /api/v1/service-request/catalog", s.handleServiceRequestCatalog)
	mux.HandleFunc("POST /api/v1/incidents/{id}/emergency-change", s.handleIncidentEmergencyChange)
	mux.HandleFunc("POST /api/v1/incidents/{id}/link-ticket", s.handleIncidentLinkTicket)
	// On-call
	mux.HandleFunc("GET /api/v1/oncall/who", s.handleOnCallWho)
	mux.HandleFunc("GET /api/v1/oncall/schedules", s.handleListOnCallSchedules)
	mux.HandleFunc("POST /api/v1/oncall/schedules", s.handleUpsertOnCallSchedule)
	mux.HandleFunc("DELETE /api/v1/oncall/schedules/{id}", s.handleDeleteOnCallSchedule)
	mux.HandleFunc("GET /api/v1/oncall/policies", s.handleListEscalationPolicies)
	mux.HandleFunc("POST /api/v1/oncall/policies", s.handleUpsertEscalationPolicy)
	mux.HandleFunc("DELETE /api/v1/oncall/policies/{id}", s.handleDeleteEscalationPolicy)
	mux.HandleFunc("GET /api/v1/oncall/pages", s.handleListOnCallPages)
	// Changes
	mux.HandleFunc("GET /api/v1/changes/windows", s.handleListChangeWindows)
	mux.HandleFunc("POST /api/v1/changes/windows", s.handleUpsertChangeWindow)
	mux.HandleFunc("DELETE /api/v1/changes/windows/{id}", s.handleDeleteChangeWindow)
	mux.HandleFunc("GET /api/v1/changes", s.handleListChanges)
	mux.HandleFunc("POST /api/v1/changes", s.handleUpsertChange)
	mux.HandleFunc("GET /api/v1/changes/{id}", s.handleGetChange)
	mux.HandleFunc("POST /api/v1/changes/{id}/link-incident", s.handleLinkChangeIncident)
	mux.HandleFunc("POST /api/v1/changes/{id}/link", s.handleChangeLink)
	mux.HandleFunc("POST /api/v1/changes/{id}/submit", s.handleChangeSubmit)
	mux.HandleFunc("POST /api/v1/changes/{id}/approve", s.handleChangeApprove)
	mux.HandleFunc("POST /api/v1/changes/{id}/reject", s.handleChangeReject)
	mux.HandleFunc("POST /api/v1/changes/{id}/start", s.handleChangeStart)
	mux.HandleFunc("POST /api/v1/changes/{id}/complete", s.handleChangeComplete)
	mux.HandleFunc("POST /api/v1/changes/{id}/rollback", s.handleChangeRollback)
	mux.HandleFunc("POST /api/v1/changes/{id}/cancel", s.handleChangeCancel)
	mux.HandleFunc("POST /api/v1/changes/{id}/schedule", s.handleChangeSchedule)
	mux.HandleFunc("GET /api/v1/incidents/{id}/related-changes", s.handleIncidentRelatedChanges)
	mux.HandleFunc("POST /api/v1/incidents/{id}/assign", s.handleAssignIncident)
	// Admin: backup / retention / cmd policy
	mux.HandleFunc("GET /api/v1/admin/backups", s.handleListBackups)
	mux.HandleFunc("POST /api/v1/admin/backups", s.handleCreateBackup)
	mux.HandleFunc("POST /api/v1/admin/backups/full", s.handleCreateFullBackup)
	mux.HandleFunc("GET /api/v1/admin/backups/{id}/download", s.handleDownloadBackup)
	mux.HandleFunc("POST /api/v1/admin/backups/{id}/restore", s.handleRestoreBackup)
	mux.HandleFunc("GET /api/v1/admin/retention", s.handleGetRetention)
	mux.HandleFunc("POST /api/v1/admin/retention", s.handleSetRetention)
	mux.HandleFunc("GET /api/v1/admin/backup-config", s.handleGetBackupCfg)
	mux.HandleFunc("POST /api/v1/admin/backup-config", s.handleSetBackupCfg)
	mux.HandleFunc("GET /api/v1/admin/support-bundle", s.handleSupportBundle)
	// License card (settings page): the open-source build reports "no gate".
	mux.HandleFunc("GET /api/v1/license", s.handleLicense)
	mux.HandleFunc("GET /upgrade", s.handleUpgradePage)
	mux.HandleFunc("GET /upgrade.js", s.handleUpgradeJS)
	mux.HandleFunc("GET /api/v1/admin/license", s.handleGetAdminLicense)
	mux.HandleFunc("POST /api/v1/admin/license", s.handleSetAdminLicense)
	mux.HandleFunc("POST /api/v1/admin/license/activate", s.handleActivateAdminLicense)
	mux.HandleFunc("DELETE /api/v1/admin/license", s.handleDeleteAdminLicense)
	mux.HandleFunc("GET /api/v1/admin/cmd-policy", s.handleGetCmdPolicy)
	mux.HandleFunc("POST /api/v1/admin/cmd-policy", s.handleSetCmdPolicy)
	mux.HandleFunc("GET /api/v1/admin/ai/billing-reconcile", s.handleAIBillingReconcile)
	mux.HandleFunc("GET /api/v1/admin/ai/prompts", s.handleAIPrompts)
	mux.HandleFunc("POST /api/v1/tickets/{id}", s.handleUpdateTicket)
	mux.HandleFunc("POST /api/v1/tickets/{id}/comment", s.handleCommentTicket)
	mux.HandleFunc("DELETE /api/v1/tickets/{id}", s.handleDeleteTicket)
	// Log aggregation (agent ingest is fingerprint-authed) + search + diagnosis
	mux.HandleFunc("POST /api/v1/agent/logs", s.handleAgentLogs)
	mux.HandleFunc("GET /api/v1/logs", s.handleSearchLogs)
	mux.HandleFunc("POST /api/v1/logs/diagnose", s.handleLogDiagnose)
	// Notification center (unified message feed)
	mux.HandleFunc("GET /api/v1/messages", s.handleListMessages)
	mux.HandleFunc("POST /api/v1/messages/read", s.handleMarkMessagesRead)
	mux.HandleFunc("POST /api/v1/messages/read-all", s.handleMarkAllMessagesRead)
	// AI: config + inspection + incident diagnosis
	mux.HandleFunc("GET /api/v1/ai/config", s.handleGetAIConfig)
	mux.HandleFunc("POST /api/v1/ai/config", s.handleSetAIConfig)
	mux.HandleFunc("GET /api/v1/ai/tool-audit", s.handleListAIToolAudit)
	mux.HandleFunc("GET /api/v1/audit-export", s.handleGetAuditExport)
	mux.HandleFunc("POST /api/v1/audit-export", s.handleSetAuditExport)
	mux.HandleFunc("GET /api/v1/auth/oidc/config", s.handleGetOIDCConfig)
	mux.HandleFunc("POST /api/v1/auth/oidc/config", s.handleSetOIDCConfig)
	mux.HandleFunc("GET /api/v1/auth/oidc/info", s.handleOIDCLoginInfo)
	mux.HandleFunc("GET /api/v1/auth/oidc/login", s.handleOIDCLogin)
	mux.HandleFunc("GET /api/v1/auth/oidc/callback", s.handleOIDCCallback)
	mux.HandleFunc("GET /api/v1/auth/sso/config", s.handleGetSSOConfig)
	mux.HandleFunc("POST /api/v1/auth/sso/config", s.handleSetSSOConfig)
	mux.HandleFunc("GET /api/v1/auth/sso/info", s.handleSSOLoginInfo)
	mux.HandleFunc("GET /api/v1/auth/feishu/login", s.handleSSOLogin)
	mux.HandleFunc("GET /api/v1/auth/feishu/callback", s.handleSSOCallback)
	mux.HandleFunc("GET /api/v1/auth/dingtalk/login", s.handleSSOLogin)
	mux.HandleFunc("GET /api/v1/auth/dingtalk/callback", s.handleSSOCallback)
	mux.HandleFunc("GET /api/v1/auth/wechat/login", s.handleSSOLogin)
	mux.HandleFunc("GET /api/v1/auth/wechat/callback", s.handleSSOCallback)
	mux.HandleFunc("GET /api/v1/auth/wecom/login", s.handleSSOLogin)
	mux.HandleFunc("GET /api/v1/auth/wecom/callback", s.handleSSOCallback)
	mux.HandleFunc("GET /api/v1/auth/sso/identities", s.handleListSSOIdentities)
	mux.HandleFunc("DELETE /api/v1/auth/sso/identities/{provider}", s.handleUnbindSSOIdentity)
	mux.HandleFunc("POST /api/v1/ai/test", s.handleTestAIConfig)
	mux.HandleFunc("POST /api/v1/ai/test-embed", s.handleTestEmbedConfig)
	mux.HandleFunc("POST /api/v1/ai/test-speech", s.handleTestSpeechConfig)
	mux.HandleFunc("POST /api/v1/ai/speech/stt", s.handleAISpeechSTT)
	mux.HandleFunc("POST /api/v1/ai/speech/tts", s.handleAISpeechTTS)
	mux.HandleFunc("GET /api/v1/ai/speech/status", s.handleAISpeechStatus)
	mux.HandleFunc("POST /api/v1/ai/test-rerank", s.handleTestRerankConfig)
	mux.HandleFunc("POST /api/v1/ai/test-weknora", s.handleTestWeKnoraConfig)
	mux.HandleFunc("POST /api/v1/ai/list-weknora-kbs", s.handleListWeKnoraKBs)
	mux.HandleFunc("POST /api/v1/ai/mcp-clients/test", s.handleTestMCPClient)
	mux.HandleFunc("POST /api/v1/ai/mcp-clients/sync", s.handleSyncMCPClient)
	mux.HandleFunc("POST /api/v1/ai/terminal-access", s.handleAITerminalAccess)
	mux.HandleFunc("POST /api/v1/ai/chat", s.requirePro("AI 智能运维对话", s.handleAIChat))
	// docs/INSTALL_EN.md 的「app-aligned public endpoints」表里写的是 POST /api/v1/chat
	// （注明"兼容旧的 /ai/chat"），但这条路由一直没注册——照文档接的客户端拿到的是 404。
	// 两个路径指向同一个 handler，文档与实现就都成立了。
	mux.HandleFunc("POST /api/v1/chat", s.requirePro("AI 智能运维对话", s.handleAIChat))
	mux.HandleFunc("POST /api/v1/ai/assist", s.requirePro("AI 辅助诊断", s.handleAIAssist))                     // 全站「AI 辅助」按钮统一入口（任务化 SSE）
	mux.HandleFunc("POST /api/v1/ai/assist/feedback", s.handleAIAssistFeedback)    // 采纳/评价 AI 辅助结果 → 学习闭环强化
	mux.HandleFunc("POST /api/v1/ai/write-approval", s.handleIssueAIWriteApproval) // 写工具 per-action 审批令牌
	mux.HandleFunc("POST /api/v1/ai/followup", s.handleAIFollowup)                 // AI 结论一键转动作（建工单/记时间线/关联变更）
	mux.HandleFunc("GET /api/v1/ai/runs", s.handleListAIRuns)                      // Wave2 AI Run 列表
	mux.HandleFunc("GET /api/v1/ai/runs/{id}", s.handleGetAIRun)                   // Wave2 AI Run 详情
	mux.HandleFunc("GET /api/v1/ai/duty-context", s.handleDutyContext)             // 值班晨报态势汇总（供前端流式生成）
	mux.HandleFunc("GET /api/v1/ai/copilot/context", s.handleAICopilotContext)     // On-call Copilot 工作台上下文
	mux.HandleFunc("GET /api/v1/ai/skill-packs", s.handleListSkillPacks)           // 行业知识包清单
	mux.HandleFunc("POST /api/v1/ai/skill-packs/import", s.handleImportSkillPacks)
	mux.HandleFunc("GET /api/v1/ai/skills/export", s.handleExportCustomerSkillPack)
	mux.HandleFunc("POST /api/v1/ai/skills/import", s.handleImportCustomerSkillPack)
	mux.HandleFunc("GET /api/v1/ai/skills", s.handleListSkills) // AI 技能库（自进化提炼产物）
	mux.HandleFunc("DELETE /api/v1/ai/skills/{id}", s.handleDeleteSkill)
	mux.HandleFunc("POST /api/v1/ai/skills/{id}/archive", s.handleArchiveSkill)
	mux.HandleFunc("POST /api/v1/ai/skills/{id}/scope", s.handleSetSkillScope)
	mux.HandleFunc("POST /api/v1/ai/skills/merge", s.handleMergeSkills)
	mux.HandleFunc("POST /api/v1/ai/skills/distill", s.handleDistillSkills) // 手动触发技能提炼
	mux.HandleFunc("GET /api/v1/ai/memories", s.handleListMemories)         // AI 记忆浏览器（只读列表 + 可删）
	mux.HandleFunc("DELETE /api/v1/ai/memories/{id}", s.handleDeleteMemory)
	mux.HandleFunc("GET /api/v1/ai/stats", s.handleAIStats)                // AI 调用延迟/失败率/粗估 token 仪表（PG 永久）
	mux.HandleFunc("GET /api/v1/ai/usage/history", s.handleAIUsageHistory) // 成本/Token 历史组合曲线
	mux.HandleFunc("GET /api/v1/ai/usage/by-user", s.handleAIUsageByUser)  // 按用户成本分析
	mux.HandleFunc("GET /api/v1/ai/experiments/stats", s.handleAIExperimentStats)
	mux.HandleFunc("GET /api/v1/ai/experiments", s.handleListAIExperiments)
	mux.HandleFunc("POST /api/v1/ai/experiments", s.handleUpsertAIExperiment)
	mux.HandleFunc("PUT /api/v1/ai/experiments/{id}", s.handleUpsertAIExperiment)
	mux.HandleFunc("DELETE /api/v1/ai/experiments/{id}", s.handleDeleteAIExperiment)
	mux.HandleFunc("POST /api/v1/ops/actions/validate", s.handleOpsActionsValidate)
	mux.HandleFunc("POST /api/v1/ops/actions/apply", s.handleOpsActionsApply)
	mux.HandleFunc("GET /api/v1/audit/verify-chain", s.handleAuditVerifyChain)
	mux.HandleFunc("POST /api/v1/security/rewrap-secrets", s.handleSecurityRewrap)
	mux.HandleFunc("GET /api/v1/security/key-status", s.handleSecurityKeyStatus)
	mux.HandleFunc("GET /api/v1/security/secret-rotate", s.handleSecretRotateStatus)
	mux.HandleFunc("POST /api/v1/security/secret-rotate", s.handleRotateSecretKey)
	// Public Status Page + admin config
	mux.HandleFunc("GET /status", s.handlePublicStatusHTML)
	mux.HandleFunc("GET /api/v1/public/status", s.handlePublicStatusJSON)
	mux.HandleFunc("GET /api/v1/brand", s.handleGetBrand)
	mux.HandleFunc("GET /api/v1/brand/logo/{name}", s.handleGetBrandLogo)
	mux.HandleFunc("GET /api/v1/admin/brand", s.handleGetAdminBrand)
	mux.HandleFunc("POST /api/v1/admin/brand", s.handleSetAdminBrand)
	mux.HandleFunc("POST /api/v1/admin/brand/logo", s.handleUploadBrandLogo)
	mux.HandleFunc("DELETE /api/v1/admin/brand/logo", s.handleDeleteBrandLogo)
	mux.HandleFunc("GET /api/v1/admin/status-page", s.handleGetStatusPageConfig)
	mux.HandleFunc("POST /api/v1/admin/status-page", s.handleSetStatusPageConfig)
	mux.HandleFunc("GET /api/v1/admin/pg/slow-queries", s.handlePGSlowQueries)
	mux.HandleFunc("GET /api/v1/admin/netflow/queue", s.handleNetflowQueueStats)
	mux.HandleFunc("GET /api/v1/terminal/commands", s.handleTerminalCommands) // 终端命令永久历史（audit_log）
	mux.HandleFunc("GET /api/v1/mcp", s.handleMCP)                            // MCP Streamable HTTP：SSE 长连接 / 探测
	mux.HandleFunc("POST /api/v1/mcp", s.handleMCP)                           // MCP Streamable HTTP：JSON-RPC（JSON 或 SSE 响应）
	mux.HandleFunc("DELETE /api/v1/mcp", s.handleMCP)                         // MCP 会话结束（无服务端态，200）
	mux.HandleFunc("POST /api/v1/ai/models", s.handleAIModels)
	mux.HandleFunc("GET /api/v1/ai/inspections", s.handleListInspections)
	mux.HandleFunc("POST /api/v1/ai/inspect", s.handleRunInspection)
	mux.HandleFunc("POST /api/v1/incidents/{id}/diagnose", s.handleDiagnoseIncident)
	mux.HandleFunc("POST /api/v1/incidents/{id}/diagnose-chat", s.handleDiagnoseChatIncident)
	mux.HandleFunc("GET /api/v1/incidents/{id}/diagnose-chat", s.handleGetDiagnosisChatHistory)
	mux.HandleFunc("POST /api/v1/incidents/{id}/diagnosis-feedback", s.handleDiagnosisFeedback)
	// AI 经验规则库
	mux.HandleFunc("GET /api/v1/experience-rules", s.handleListExperienceRules)
	mux.HandleFunc("POST /api/v1/experience-rules", s.handleCreateExperienceRule)
	mux.HandleFunc("DELETE /api/v1/experience-rules/{id}", s.handleDeleteExperienceRule)
	// Sreyun Agent — 自主运维 Agent
	mux.HandleFunc("POST /api/v1/hermes/chat", s.handleSreyunChat)
	mux.HandleFunc("GET /api/v1/hermes/suggestions", s.handleSreyunSuggestions)
	mux.HandleFunc("GET /api/v1/hermes/status", s.handleSreyunStatus)
	mux.HandleFunc("POST /api/v1/hermes/parse", s.handleSreyunParse)
	mux.HandleFunc("GET /api/v1/hermes/sessions", s.handleSreyunSessions)
	mux.HandleFunc("GET /api/v1/hermes/sessions/{id}", s.handleSreyunSession)
	mux.HandleFunc("POST /api/v1/hermes/sessions/{id}/undo", s.handleSreyunSessionUndo)
	mux.HandleFunc("GET /api/v1/hermes/rules", s.handleSreyunListRules)
	mux.HandleFunc("POST /api/v1/hermes/rules", s.handleSreyunUpsertRule)
	mux.HandleFunc("DELETE /api/v1/hermes/rules/{id}", s.handleSreyunDeleteRule)
	mux.HandleFunc("GET /api/v1/hermes/templates", s.handleSreyunListTemplates)
	mux.HandleFunc("POST /api/v1/hermes/templates", s.handleSreyunUpsertTemplate)
	mux.HandleFunc("DELETE /api/v1/hermes/templates/{id}", s.handleSreyunDeleteTemplate)
	// Terminal enhancements
	mux.HandleFunc("GET /api/v1/terminal/sessions", s.handleListTerminalSessions)
	mux.HandleFunc("GET /api/v1/terminal/sessions/{id}/replay", s.handleTerminalReplay)
	mux.HandleFunc("GET /api/v1/terminal/sessions/{id}/observe", s.handleTerminalObserve)
	// Port forwarding (TCP mapping + HTTP reverse proxy)
	mux.HandleFunc("GET /api/v1/forward", s.handleForwardList)
	mux.HandleFunc("POST /api/v1/forward", s.handleForwardCreate)
	mux.HandleFunc("DELETE /api/v1/forward/{id}", s.handleForwardDelete)
	mux.HandleFunc("PUT /api/v1/forward/{id}", s.handleForwardEdit)
	mux.HandleFunc("PUT /api/v1/forward/{id}/toggle", s.handleForwardToggle)
	mux.HandleFunc("POST /api/v1/forward/{id}/copy", s.handleForwardCopy)
	// 端口范围批量组：整组删除 / 启停 / 复制 / 编辑（避免几百条逐条操作）
	mux.HandleFunc("DELETE /api/v1/forward/group/{gid}", s.handleForwardGroupDelete)
	mux.HandleFunc("PUT /api/v1/forward/group/{gid}/toggle", s.handleForwardGroupToggle)
	mux.HandleFunc("POST /api/v1/forward/group/{gid}/copy", s.handleForwardGroupCopy)
	mux.HandleFunc("PUT /api/v1/forward/group/{gid}/edit", s.handleForwardGroupEdit)
	mux.HandleFunc("GET /api/v1/forward/stats", s.handleForwardStats)
	mux.HandleFunc("GET /api/v1/forward/health", s.handleForwardHealth)
	// HTTP proxy shortcuts (saved configs)
	mux.HandleFunc("GET /api/v1/http-proxy", s.handleHTTPProxyList)
	mux.HandleFunc("POST /api/v1/http-proxy", s.handleHTTPProxyCreate)
	mux.HandleFunc("DELETE /api/v1/http-proxy/{id}", s.handleHTTPProxyDelete)
	mux.HandleFunc("PUT /api/v1/http-proxy/{id}", s.handleHTTPProxyEdit)
	mux.HandleFunc("PUT /api/v1/http-proxy/{id}/toggle", s.handleHTTPProxyToggle)
	mux.HandleFunc("POST /api/v1/http-proxy/{id}/copy", s.handleHTTPProxyCopy)
	// External data sources (Loki / Prometheus): AI query + log search + alert queries
	// ---- CI/CD (GitLab CI / GitHub Actions / Gitee Go) ----
	mux.HandleFunc("GET /api/v1/cicd/connections", s.handleCICDConnectionList)
	mux.HandleFunc("POST /api/v1/cicd/connections", s.handleCICDConnectionCreate)
	mux.HandleFunc("POST /api/v1/cicd/connections/test", s.handleCICDConnectionTest)
	mux.HandleFunc("PUT /api/v1/cicd/connections/{id}", s.handleCICDConnectionUpdate)
	mux.HandleFunc("DELETE /api/v1/cicd/connections/{id}", s.handleCICDConnectionDelete)
	mux.HandleFunc("GET /api/v1/cicd/overview", s.handleCICDOverview)
	mux.HandleFunc("GET /api/v1/cicd/runs", s.handleCICDRuns)
	mux.HandleFunc("GET /api/v1/cicd/runs/{id}/jobs", s.handleCICDRunJobs)
	mux.HandleFunc("GET /api/v1/cicd/jobs/{id}/log", s.handleCICDJobLog)
	mux.HandleFunc("POST /api/v1/cicd/runs/{id}/retry", s.handleCICDRunRetry)
	mux.HandleFunc("POST /api/v1/cicd/runs/{id}/cancel", s.handleCICDRunCancel)
	mux.HandleFunc("POST /api/v1/cicd/runs/{id}/diagnose", s.handleCICDRunDiagnose)
	mux.HandleFunc("POST /api/v1/cicd/trigger", s.handleCICDTrigger)

	mux.HandleFunc("GET /api/v1/datasources", s.handleDataSourceList)
	mux.HandleFunc("POST /api/v1/datasources", s.handleDataSourceCreate)
	mux.HandleFunc("POST /api/v1/datasources/test", s.handleDataSourceTest)
	mux.HandleFunc("PUT /api/v1/datasources/{id}", s.handleDataSourceUpdate)
	mux.HandleFunc("DELETE /api/v1/datasources/{id}", s.handleDataSourceDelete)
	mux.HandleFunc("POST /api/v1/datasources/{id}/query", s.handleDataSourceQuery)
	mux.HandleFunc("GET /api/v1/datasources/{id}/labels", s.handleDataSourceLabels)
	mux.HandleFunc("GET /api/v1/k8s/clusters", s.handleListK8sClusters)
	mux.HandleFunc("POST /api/v1/k8s/clusters", s.handleUpsertK8sCluster)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}", s.handleGetK8sCluster)
	mux.HandleFunc("PUT /api/v1/k8s/clusters/{id}", s.handleUpsertK8sCluster)
	mux.HandleFunc("DELETE /api/v1/k8s/clusters/{id}", s.handleDeleteK8sCluster)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/test", s.handleTestK8sCluster)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/overview", s.handleK8sOverview)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/namespaces", s.handleK8sNamespaces)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/nodes", s.handleK8sNodes)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/pods", s.handleK8sPods)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/deployments", s.handleK8sDeployments)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/events", s.handleK8sEvents)
	mux.HandleFunc("GET /api/v1/k8s/clusters/{id}/pods/{ns}/{name}/log", s.handleK8sPodLog)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/deployments/{ns}/{name}/scale", s.handleK8sScaleDeployment)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/deployments/{ns}/{name}/restart", s.handleK8sRestartDeployment)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/deployments/{ns}/{name}/undo", s.handleK8sUndoDeployment)
	mux.HandleFunc("DELETE /api/v1/k8s/clusters/{id}/pods/{ns}/{name}", s.handleK8sDeletePod)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/pods/{ns}/{name}/exec", s.handleK8sPodExec)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/apply", s.handleK8sApply)
	mux.HandleFunc("POST /api/v1/k8s/clusters/{id}/namespaces", s.handleK8sCreateNamespace)
	// SQL toolkit (MySQL beautify / audit / optimize + read-only connections)
	mux.HandleFunc("POST /api/v1/sql/beautify", s.handleSQLBeautify)
	mux.HandleFunc("POST /api/v1/sql/audit", s.handleSQLAudit)
	mux.HandleFunc("POST /api/v1/sql/optimize", s.handleSQLOptimize)
	mux.HandleFunc("POST /api/v1/sql/analyze", s.handleSQLAnalyze)
	mux.HandleFunc("GET /api/v1/sql/connections", s.handleListMySQLConnections)
	mux.HandleFunc("POST /api/v1/sql/connections", s.handleUpsertMySQLConnection)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}", s.handleGetMySQLConnection)
	mux.HandleFunc("PUT /api/v1/sql/connections/{id}", s.handleUpsertMySQLConnection)
	mux.HandleFunc("DELETE /api/v1/sql/connections/{id}", s.handleDeleteMySQLConnection)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/test", s.handleTestMySQLConnection)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/explain", s.handleMySQLExplain)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/query", s.handleSQLWorkbenchQuery)
	// 流式查询与 CSV 导出：边读边发、随时可停（见 sql_query_stream.go）。
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/query/stream", s.handleSQLQueryStream)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/query/export", s.handleSQLQueryExport)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/exec-ddl", s.handleMySQLExecDDL)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}/schema", s.handleMySQLSchema)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}/schema/health", s.handleMySQLSchemaHealth)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}/processlist", s.handleMySQLProcesslist)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}/locks", s.handleMySQLLocks)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/slow-sql/run", s.handleSlowSQLRun)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}/slow-sql/latest", s.handleSlowSQLLatest)
	mux.HandleFunc("GET /api/v1/sql/connections/{id}/slow-sql/ps-limits", s.handleSlowSQLPSLimits)
	mux.HandleFunc("POST /api/v1/sql/connections/{id}/slow-sql/ps-limits/apply", s.handleSlowSQLApplyPSLimits)
	mux.HandleFunc("GET /api/v1/sql/slow-sql/reports", s.handleSlowSQLReports)
	mux.HandleFunc("GET /api/v1/sql/history", s.handleSQLQueryHistory)
	mux.HandleFunc("POST /api/v1/sql/history", s.handleAppendSQLQueryHistory)
	mux.HandleFunc("POST /api/v1/sql/change-requests", s.handleCreateSQLChangeRequest)
	mux.HandleFunc("GET /api/v1/sql/change-requests", s.handleListSQLChangeRequests)
	mux.HandleFunc("POST /api/v1/sql/change-requests/{id}/approve", s.handleApproveSQLChangeRequest)
	mux.HandleFunc("POST /api/v1/sql/change-requests/{id}/reject", s.handleRejectSQLChangeRequest)
	mux.HandleFunc("POST /api/v1/sql/change-requests/{id}/execute", s.handleExecuteSQLChangeRequest)
	// HTTP proxy auth token for window.open() scenarios
	mux.HandleFunc("GET /api/v1/proxy-token", s.handleProxyToken)
	// HTTP proxy: support all methods (GET/POST/PUT/DELETE/PATCH)
	mux.HandleFunc("GET /proxy/{hostID}/{port}/{path...}", s.handleHTTPProxy)
	mux.HandleFunc("POST /proxy/{hostID}/{port}/{path...}", s.handleHTTPProxy)
	mux.HandleFunc("PUT /proxy/{hostID}/{port}/{path...}", s.handleHTTPProxy)
	mux.HandleFunc("DELETE /proxy/{hostID}/{port}/{path...}", s.handleHTTPProxy)
	mux.HandleFunc("PATCH /proxy/{hostID}/{port}/{path...}", s.handleHTTPProxy)
	// Port forwarding: agent reverse channel (fingerprint-gated, not session-gated)
	mux.HandleFunc("GET /api/v1/agent/forward/wait", s.handleAgentForwardWait)
	mux.HandleFunc("GET /api/v1/agent/forward/rx", s.handleAgentForwardRx)
	mux.HandleFunc("POST /api/v1/agent/forward/tx", s.handleAgentForwardTx)
	// Hardware + NetFlow: agent ingest (fingerprint-gated)
	mux.HandleFunc("POST /api/v1/agent/backfill", s.handleAgentBackfill)
	mux.HandleFunc("POST /api/v1/agent/hardware", s.handleAgentHardware)
	mux.HandleFunc("POST /api/v1/agent/netflow", s.handleAgentNetFlow)
	// SNMP: agent ingest (fingerprint-gated)
	mux.HandleFunc("POST /api/v1/agent/snmp", s.handleAgentSNMP)
	mux.HandleFunc("POST /api/v1/agent/snmp/trap", s.handleAgentSNMPTrap)
	mux.HandleFunc("POST /api/v1/agent/dnsmap", s.handleAgentDNSMap)
	mux.HandleFunc("POST /api/v1/agent/content-audit", s.handleAgentContentAudit)
	mux.HandleFunc("POST /api/v1/integrations/content-audit", s.handleGatewayContentAudit)
	mux.HandleFunc("GET /api/v1/content-audit/hosts", s.handleContentAuditHosts)
	mux.HandleFunc("GET /api/v1/content-audit", s.handleContentAudit)
	// Host security scan (Agent module + OSV)
	mux.HandleFunc("GET /api/v1/security/overview", s.handleSecurityOverview)
	mux.HandleFunc("POST /api/v1/security/host/scan", s.handleHostSecurityScan)
	mux.HandleFunc("GET /api/v1/security/host/scans", s.handleHostSecurityScans)
	mux.HandleFunc("GET /api/v1/security/host/scans/{id}", s.handleHostSecurityScanGet)
	mux.HandleFunc("POST /api/v1/security/host/scans/{id}/cancel", s.handleHostSecurityScanCancel)
	mux.HandleFunc("GET /api/v1/security/host/summary", s.handleHostSecuritySummary)
	mux.HandleFunc("GET /api/v1/security/host/config", s.handleGetHostSecurityConfig)
	mux.HandleFunc("POST /api/v1/security/host/config", s.handleSetHostSecurityConfig)
	mux.HandleFunc("GET /api/v1/security/findings/status", s.handleListSecurityFindingStates)
	mux.HandleFunc("POST /api/v1/security/findings/status", s.handleUpdateSecurityFindingState)
	// Web vulnerability scan (Nuclei)
	mux.HandleFunc("GET /api/v1/security/web/targets", s.handleListWebTargets)
	mux.HandleFunc("POST /api/v1/security/web/targets", s.handleUpsertWebTarget)
	mux.HandleFunc("PUT /api/v1/security/web/targets/{id}", s.handleUpsertWebTarget)
	mux.HandleFunc("DELETE /api/v1/security/web/targets/{id}", s.handleDeleteWebTarget)
	mux.HandleFunc("POST /api/v1/security/web/targets/{id}/scan", s.handleWebTargetScan)
	mux.HandleFunc("POST /api/v1/security/web/targets/import-openapi", s.handleImportWebOpenAPIScope)
	mux.HandleFunc("GET /api/v1/security/web/scans", s.handleWebScans)
	mux.HandleFunc("GET /api/v1/security/web/scans/{id}", s.handleWebScanGet)
	mux.HandleFunc("POST /api/v1/security/web/scans/{id}/cancel", s.handleWebScanCancel)
	mux.HandleFunc("GET /api/v1/security/web/config", s.handleGetWebSecurityConfig)
	mux.HandleFunc("POST /api/v1/security/web/config", s.handleSetWebSecurityConfig)
	mux.HandleFunc("GET /api/v1/security/web/engine", s.handleWebEngineStatus)
	mux.HandleFunc("POST /api/v1/security/web/engine/refresh", s.handleWebEngineRefresh)
	// Detection libraries (Nuclei templates, sqlmap signatures, payload/POC corpora)
	mux.HandleFunc("GET /api/v1/security/feeds", s.handleSecurityFeedStatus)
	mux.HandleFunc("POST /api/v1/security/feeds/config", s.handleSetSecurityFeedConfig)
	mux.HandleFunc("POST /api/v1/security/feeds/update", s.handleSecurityFeedUpdate)
	mux.HandleFunc("POST /api/v1/security/feeds/cancel", s.handleSecurityFeedCancel)
	mux.HandleFunc("POST /api/v1/security/feeds/test", s.handleSecurityFeedTest)
	// Hardware + NetFlow: frontend query
	mux.HandleFunc("GET /api/v1/hardware/health", s.handleHardwareHealth)
	mux.HandleFunc("GET /api/v1/hardware/history", s.handleHardwareHistory)
	mux.HandleFunc("GET /api/v1/hardware/events", s.handleHardwareEvents)
	mux.HandleFunc("DELETE /api/v1/hardware/{hostID}", s.handleDeleteHardware)
	// Hyper-V 虚拟机: agent ingest (fingerprint-gated) + frontend query
	mux.HandleFunc("POST /api/v1/agent/hyperv", s.handleAgentHyperV)
	mux.HandleFunc("GET /api/v1/hyperv/list", s.handleHyperVList)
	mux.HandleFunc("GET /api/v1/hyperv/events", s.handleHyperVEvents)
	mux.HandleFunc("POST /api/v1/hyperv/cleanup-duplicates", s.handleCleanupHyperVDuplicates)
	mux.HandleFunc("DELETE /api/v1/hyperv/{hostID}", s.handleDeleteHyperV)
	mux.HandleFunc("POST /api/v1/hyperv/{hostID}/guests/{vmID}/power", s.handleHyperVPower)
	mux.HandleFunc("POST /api/v1/hyperv/{hostID}/guests/{vmID}/config", s.handleHyperVConfig)
	mux.HandleFunc("POST /api/v1/agent/containers", s.handleAgentContainers)
	mux.HandleFunc("GET /api/v1/containers/list", s.handleContainerList)
	mux.HandleFunc("POST /api/v1/containers/{hostID}/{id}/action", s.handleContainerAction)
	mux.HandleFunc("GET /api/v1/containers/{hostID}/{id}/logs", s.handleContainerLogs)
	mux.HandleFunc("POST /api/v1/containers/{hostID}/{id}/exec", s.handleContainerExec)
	mux.HandleFunc("GET /api/v1/containers/{hostID}/{id}/terminal", s.handleContainerTerminal)
	mux.HandleFunc("GET /api/v1/containers/compose", s.handleContainerComposeList)
	mux.HandleFunc("POST /api/v1/containers/compose/{hostID}/action", s.handleContainerComposeAction)
	mux.HandleFunc("GET /api/v1/netflow/hosts", s.handleNetFlowHosts)
	mux.HandleFunc("GET /api/v1/netflow/summary", s.handleNetFlowSummary)
	mux.HandleFunc("GET /api/v1/netflow/ip-history", s.handleNetFlowIPHistory)
	mux.HandleFunc("GET /api/v1/netflow/flows", s.handleNetFlowFlows)
	mux.HandleFunc("GET /api/v1/netflow/packets", s.handleNetFlowPackets)
	// SNMP: frontend query
	mux.HandleFunc("GET /api/v1/snmp/hosts", s.handleSNMPHosts)
	mux.HandleFunc("GET /api/v1/snmp/list", s.handleSNMPList)
	mux.HandleFunc("DELETE /api/v1/snmp/{hostID}", s.handleDeleteSNMP)
	mux.HandleFunc("GET /api/v1/snmp/interface-history", s.handleSNMPInterfaceHistory)
	mux.HandleFunc("GET /api/v1/snmp/traps", s.handleSNMPTraps)
	mux.HandleFunc("GET /api/v1/hosts/meta", s.handleHostsMeta)
	mux.HandleFunc("GET /api/v1/install/info", s.handleInstallInfo)
	mux.HandleFunc("POST /api/v1/install/reset-token", s.handleResetToken)
	mux.HandleFunc("POST /api/v1/install/revoke-token", s.handleRevokeInstallToken)
	mux.HandleFunc("POST /api/v1/install/token-policy", s.handleSetInstallTokenPolicy)
	mux.HandleFunc("GET /install.sh", s.handleInstallScript)
	mux.HandleFunc("GET /install.ps1", s.handleInstallScript)
	mux.HandleFunc("GET /install-relay.sh", s.handleRelayInstallScript)
	mux.HandleFunc("GET /install-relay.ps1", s.handleRelayInstallScript)
	mux.HandleFunc("GET /uninstall.sh", s.handleUninstallScript)
	mux.HandleFunc("GET /uninstall.ps1", s.handleUninstallScript)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	// 平台自身可观测（docs/CAPACITY.md、CHANGELOG 均已承诺）：handler 早在 v0.20.39 就写好，
	// 却从未注册，Prometheus 抓过来一直是 SPA 外壳 / 404。鉴权在 handler 内（令牌或完整会话）。
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	// robots.txt：监控控制台不应被搜索引擎索引（内容需鉴权，索引 URL 也徒增暴露面）。
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
	})
	// P3-1: WebSocket push endpoint for real-time updates
	mux.HandleFunc("GET /ws/push", s.handlePushWS)
	// 未注册的 /api/ 路径一律 404 JSON —— 必须排在 "GET /" 之前理解其存在意义：
	//
	// `GET /` 是**根子树模式**，在 Go 的 ServeMux 里匹配任意路径。没有这条兜底时，
	// 一个 POST 到不存在的接口会被判成"路径匹配（GET /）、方法不符"，回 **405**。
	// 于是"这台面板的版本里没有这个接口"在用户眼里成了一句莫名其妙的
	// "HTTP 405 Method Not Allowed"——方向完全指错。
	//
	// 老部署升级上来最容易撞：compose 里 image 还是本地缓存的旧 latest，或 .env 钉了
	// 旧 AIOPS_IMAGE_TAG，前端已经有了新按钮、后端还是旧二进制。真实反馈就是这么来的
	// （批量变更分组 → "修改失败 HTTP 405"）。
	//
	// `/api/` 比 `/` 更具体，所以每一条真实注册的 API 路由仍然优先命中；只有确实不存在的
	// 才落到这里，而且**对所有方法**都回同一个 404，不再有假 405。
	// 逐个方法注册而不是一条 `/api/`：后者是"任意方法 + 较具体路径"，与 `GET /` 的
	// "单一方法 + 最泛路径"互不包含，Go 的 ServeMux 会判定冲突并在注册期 panic。
	// 按方法展开之后，`GET /api/` 严格比 `GET /` 更具体（后者让位），其余方法则与
	// `GET /` 根本不重叠。HEAD 不注册——Go 的 GET 模式本身就吃 HEAD，再注册会冲突。
	apiMethods := []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}
	// 兜底自己也要分清两件事，否则会把"方法用错了"也说成"接口不存在"：
	// 拿同一条路径换个方法再问一次 mux，命中的模式不是本兜底，就说明这条路径**确实有**
	// 路由，只是方法不对 —— 那才是真正该回 405 的情形，并且要在 Allow 里告诉对方哪些方法可用。
	otherMethods := func(r *http.Request) []string {
		var out []string
		for _, m := range apiMethods {
			if m == r.Method {
				continue
			}
			probe := r.Clone(r.Context())
			probe.Method = m
			// 命中的若是兜底本身（"<方法> /api/"）或根子树（"<方法> /"），都不算"这条路径
			// 支持该方法"——根子树匹配任意路径，认它就会得出"这个接口支持 GET"的假结论。
			if _, pattern := mux.Handler(probe); pattern != "" &&
				!strings.HasSuffix(pattern, " /api/") && !strings.HasSuffix(pattern, " /") {
				out = append(out, m)
			}
		}
		return out
	}
	apiNotFound := func(w http.ResponseWriter, r *http.Request) {
		if allow := otherMethods(r); len(allow) > 0 {
			list := strings.Join(allow, ", ")
			w.Header().Set("Allow", list)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
				"error": Tr(r, "common.api_method_not_allowed", r.Method, r.URL.Path, list),
			})
			return
		}
		// 把**正在跑的版本号**一起说出来：用户拿它和页面/镜像 tag 一比就知道是不是没换成，
		// 否则"升级面板后重试"听着像客套话，没人知道该去核对什么。
		//
		// 用的是新增的 _versioned 键，而不是给原键加一个占位符：语言包与 handlers.go
		// 不一定同步（开源镜像仓那份 handlers.go 就是分叉维护的），改原键的参数个数会让
		// 不同步的一侧渲染出 %!s(MISSING)。新增键的话，两边各自都是自洽的。
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": Tr(r, "common.api_not_found_versioned", r.Method, r.URL.Path, appVersion),
		})
	}
	for _, m := range apiMethods {
		mux.HandleFunc(m+" /api/", apiNotFound)
	}
	// 同一件事还要在**根**上再兜一层，否则上面那层只挡得住 /api/ 开头的路径。
	//
	// `GET /` 是根子树模式，匹配任意路径。一个 POST 到任何未注册路径，Go 会判成
	// "路径匹配（GET /）、方法不符"，回一个**纯文本 405 Method Not Allowed**——
	// 没有 JSON、没有原因、没有下一步，正是最误导人的那种回答：用户以为是"方法用错了"，
	// 实际是"这台面板的二进制里根本没有这个接口"。
	//
	// 真实场景就是新旧不匹配：Service Worker 缓存了新版页面、容器里还是旧二进制
	// （compose 没真的换镜像、或 .env 钉了旧 tag），新页面调新接口 → 纯文本 405。
	// 已注册的非 /api 写接口（POST/PUT/PATCH/DELETE /proxy/{hostID}/{port}/{path...}）
	// 是更具体的模式，照常优先命中，这里只接住真正没人认领的那些。
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		mux.HandleFunc(m+" /", apiNotFound)
	}
	mux.HandleFunc("GET /", s.handleDashboard)
	// static assets served from the embedded web/ dir
	if sub, err := fs.Sub(webFS, "web"); err == nil {
		fsrv := http.FileServer(http.FS(sub))
		// Serve style.css with no-cache (like /app.js). The raw FileServer set no
		// Cache-Control, so browsers HTTP-cached the CSS and kept showing an old
		// layout for a full deploy cycle after every UI tweak. no-cache forces a
		// revalidation so a redeploy is visible on the next load.
		mux.HandleFunc("GET /style.css", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			data, err := webFS.ReadFile("web/style.css")
			if err != nil {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = w.Write(data)
		})
		// /app.js: 把 web/js/ 下的源模块按依赖顺序拼成【单个脚本】返回（只拼一次，带强 ETag），
		// 源码保持拆分(便于维护)，运行时=单文件。见 web_appjs.go。
		mux.HandleFunc("GET /app.js", serveClassicAppJS)
		mux.Handle("GET /theme-init.js", fsrv) // 主题预置（外置内联脚本，配合 CSP 去 unsafe-inline）
		mux.Handle("GET /i18n-dashboard.js", fsrv)
		mux.Handle("GET /i18n-dashboard.en.js", fsrv)
		mux.Handle("GET /i18n-dashboard.zh-TW.js", fsrv)
		// P2-1: support split CSS/JS modules
		// 注意：不能 StripPrefix——文件在 web/js、web/css 子目录下，需保留前缀映射到子目录。
		mux.Handle("GET /css/", fsrv)
		mux.Handle("GET /js/", fsrv)
		// Former Vue SPA paths stay closed (404) — classic UI only.
		mux.HandleFunc("GET /v2/", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		mux.HandleFunc("GET /v2", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
		mux.Handle("GET /manifest.json", fsrv)
		mux.Handle("GET /icon.svg", fsrv)
		// Service Worker: needs Service-Worker-Allowed header for root scope control
		mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			w.Header().Set("Service-Worker-Allowed", "/")
			w.Header().Set("Cache-Control", "no-cache")
			data, err := webFS.ReadFile("web/sw.js")
			if err != nil {
				http.Error(w, "not found", 404)
				return
			}
			// The cache name embeds the release version so every upgrade ships
			// different sw.js bytes — otherwise browsers never update the worker.
			_, _ = w.Write(stampServiceWorker(data))
		})
	}
	// Windows Agent 升级助手正文。注册在 distDir 判断之外：它是服务端生成的，
	// 不读磁盘，且它正是「Agent 侧助手坏掉时的唯一逃生口」——没有 dist 目录的
	// 部署同样需要它可用。更具体的路由优先于下面的 "GET /dl/" 前缀路由。
	mux.HandleFunc("GET "+windowsUpdateHelperPath, s.handleAgentUpdateHelperScript)
	// VM 读写健康：一次请求回答「写进去了吗 / 读得到吗」，见 vm_diag.go。
	mux.HandleFunc("GET /api/v1/vm/diagnostics", s.handleVMDiagnostics)
	// agent binaries + plugins.zip for the one-line install command
	if s.distDir != "" {
		mux.HandleFunc("GET /dl/", s.handleDownload)
	}
	return mux
}

// handleDownload serves agent binaries / plugins.zip from distDir with strong
// caching so re-installs and多机 installs don't re-download the full 7.5MB every
// time. http.ServeContent 负责 Range(断点续传)+If-None-Match/If-Modified-Since
// (条件 GET→304)，我们只需补上 ETag 与 Cache-Control：
//   - ETag=size-mtime 指纹：内容不变则客户端/CDN 命中 304，只回 header 不回 body。
//   - Cache-Control: public,max-age —— 让 CDN/relay 边缘缓存；用 max-age+ETag 而非
//     immutable，因为发版后同名 URL 内容会变，必须允许重新校验才能拿到新版 agent。
//
// gzip 中间件已对 /dl/ 前缀 bypass（二进制本就是压缩态，再 gzip 无益且破坏 Range）。
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/dl/")
	if name == "" {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	checksumOnly := strings.HasSuffix(name, ".sha256")
	if checksumOnly {
		name = strings.TrimSuffix(name, ".sha256")
		if name == "" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}
	// 防目录穿越：Clean("/"+name) 消解 ../，再 Join 到 distDir。
	full := filepath.Join(s.distDir, filepath.Clean("/"+name))
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if checksumOnly {
		sum, err := distFileSHA256(full, fi, f)
		if err != nil {
			http.Error(w, "checksum failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("ETag", `"`+sum+`"`)
		_, _ = fmt.Fprintf(w, "%s  %s\n", sum, filepath.Base(name))
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, fi.Size(), fi.ModTime().UnixNano()))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set("Accept-Ranges", "bytes")
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

// distDigestEntry memoizes one dist file's SHA-256, keyed by its identity.
type distDigestEntry struct {
	size  int64
	mtime int64
	sum   string
}

// distDigests caches /dl/<file>.sha256 results. /dl/ is public and bypasses
// the API rate limiter, so recomputing a full SHA-256 over a multi-megabyte
// agent binary per request let any anonymous client pin the server's CPUs
// with a few hundred tiny requests per second.
var distDigests sync.Map // cleaned path -> distDigestEntry

// distFileSHA256 returns the hex SHA-256 of the open file f (stat fi) at path,
// recomputing only when the file's size or modification time changed (a
// release replaces the binary, which changes both).
func distFileSHA256(path string, fi os.FileInfo, f io.Reader) (string, error) {
	size, mtime := fi.Size(), fi.ModTime().UnixNano()
	if v, ok := distDigests.Load(path); ok {
		if e := v.(distDigestEntry); e.size == size && e.mtime == mtime {
			return e.sum, nil
		}
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	sum := fmt.Sprintf("%x", h.Sum(nil))
	distDigests.Store(path, distDigestEntry{size: size, mtime: mtime, sum: sum})
	return sum, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
