package main

import (
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"aiops-monitor/shared"
)

// Demo data seeding (demo mode only; AIOPS_DEMO_SEED=0 turns it off).
//
// A demo deployment starts with an empty fleet, so the server simulates one:
// ~40 hosts across an asset tree report through the same store / time-series
// paths a real agent uses, with seven days of back-filled history, logs,
// synthetic checks, SLOs, topology, business services, and a history of
// incidents and work orders. Everything downstream (alerting, incidents, SLO
// evaluation, dashboards) runs on that data unchanged.
//
// Config objects use fixed IDs and are upserted on every start (idempotent).
// One-off history (time-series backfill, incidents, tickets, logs) is written
// once; the marker file <data dir>/.demo_seed records when, and that moment is
// the reference ("epoch") for the simulated trends across restarts.

const (
	demoSeedMarker      = ".demo_seed"
	demoReportInterval  = 20 * time.Second
	demoHistoryDays     = 7
	demoAgentVersion    = "v0.20.52-demo"
	demoHostIDPrefix    = "demo-"
	demoFolderProd      = "demo-f-prod"
	demoVMQueueHighMark = 6000
)

type demoHostSpec struct {
	Name     string
	Folder   string // folder id
	IP       string
	OS       string // linux | windows
	Platform string
	Kernel   string
	Role     string // web|app|mysql|pg|redis|kafka|es|k8s|gpu|office|test
	Cores    int
	MemGB    int
	Disks    []demoDiskSpec
	CPUBase  float64
	CPUAmp   float64
	MemBase  float64
	NetMBps  float64 // peak receive MB/s
	Conns    int
	Procs    []string
	Anomaly  string // cpu_hot | mem_leak | disk_full | io_heavy | conn_surge | gpu_hot | offline
	GPUs     int
}

type demoDiskSpec struct {
	Path    string
	SizeGB  int
	UsedPct float64
	GrowDay float64 // percentage points per day
}

func (h demoHostSpec) id() string          { return demoHostIDPrefix + h.Name }
func (h demoHostSpec) fingerprint() string { return "demo-fp-" + h.Name }

var demoFolders = []HostFolderNode{
	{ID: demoFolderProd, Name: "生产环境", Children: []HostFolderNode{
		{ID: "demo-f-web", Name: "Web 前端"},
		{ID: "demo-f-app", Name: "应用服务"},
		{ID: "demo-f-db", Name: "数据库"},
		{ID: "demo-f-cache", Name: "缓存"},
		{ID: "demo-f-mq", Name: "消息与搜索"},
		{ID: "demo-f-k8s", Name: "容器平台"},
		{ID: "demo-f-gpu", Name: "AI 训练"},
	}},
	{ID: "demo-f-test", Name: "测试环境"},
	{ID: "demo-f-office", Name: "办公终端"},
}

const (
	demoUbuntu   = "Ubuntu 22.04.4 LTS"
	demoRocky    = "Rocky Linux 9.3 (Blue Onyx)"
	demoCentOS   = "CentOS Linux 7.9.2009 (Core)"
	demoWinSrv   = "Microsoft Windows Server 2019 Datacenter"
	demoWin11    = "Microsoft Windows 11 Pro"
	demoKUbuntu  = "5.15.0-105-generic"
	demoKRocky   = "5.14.0-362.8.1.el9_3.x86_64"
	demoKCentOS  = "3.10.0-1160.108.1.el7.x86_64"
	demoKWinSrv  = "10.0.17763"
	demoKWin11   = "10.0.22631"
	demoNginx    = "nginx"
	demoJava     = "java"
	demoSystemd  = "systemd"
	demoSSHD     = "sshd"
	demoNodeExpt = "node_exporter"
)

func demoLinuxDisks(root, rootUsed float64, data int, dataUsed, grow float64) []demoDiskSpec {
	out := []demoDiskSpec{{Path: "/", SizeGB: int(root), UsedPct: rootUsed, GrowDay: 0.05}}
	if data > 0 {
		out = append(out, demoDiskSpec{Path: "/data", SizeGB: data, UsedPct: dataUsed, GrowDay: grow})
	}
	return out
}

// demoFleet is the simulated estate.
var demoFleet = func() []demoHostSpec {
	var f []demoHostSpec
	web := func(i int, cpu float64, anomaly string) demoHostSpec {
		return demoHostSpec{Name: fmt.Sprintf("web-%02d", i), Folder: "demo-f-web", IP: fmt.Sprintf("10.10.1.%d", 10+i),
			OS: "linux", Platform: demoUbuntu, Kernel: demoKUbuntu, Role: "web", Cores: 8, MemGB: 16,
			Disks: demoLinuxDisks(100, 38+float64(i), 0, 0, 0), CPUBase: cpu, CPUAmp: 30, MemBase: 42,
			NetMBps: 18, Conns: 1800, Procs: []string{demoNginx, "filebeat", demoNodeExpt, demoSSHD, demoSystemd}, Anomaly: anomaly}
	}
	f = append(f, web(1, 18, ""), web(2, 20, ""), web(3, 62, "cpu_hot"), web(4, 16, ""), web(5, 22, "conn_surge"), web(6, 15, ""))
	apps := []struct {
		svc     string
		cpu     float64
		mem     float64
		anomaly string
	}{{"order", 25, 58, ""}, {"order", 24, 56, ""}, {"payment", 30, 60, "mem_leak"}, {"payment", 28, 62, ""},
		{"user", 20, 50, ""}, {"user", 19, 52, ""}, {"search-api", 32, 55, ""}, {"gateway", 35, 48, ""}}
	for i, a := range apps {
		mem := 32
		if a.anomaly == "mem_leak" {
			mem = 8
		}
		f = append(f, demoHostSpec{Name: fmt.Sprintf("app-%02d", i+1), Folder: "demo-f-app", IP: fmt.Sprintf("10.10.2.%d", 11+i),
			OS: "linux", Platform: demoRocky, Kernel: demoKRocky, Role: "app", Cores: 16, MemGB: mem,
			Disks: demoLinuxDisks(100, 44, 200, 35, 0.2), CPUBase: a.cpu, CPUAmp: 28, MemBase: a.mem, NetMBps: 9, Conns: 900,
			Procs: []string{demoJava, a.svc + "-service", "filebeat", demoNodeExpt, demoSSHD, demoSystemd}, Anomaly: a.anomaly})
	}
	db := func(name, role, plat, kern string, ip string, cores, mem int, dataGB int, used float64, anomaly string) demoHostSpec {
		procs := map[string][]string{"mysql": {"mysqld", "mysqld_exporter"}, "pg": {"postgres", "postgres_exporter"}}[role]
		return demoHostSpec{Name: name, Folder: "demo-f-db", IP: ip, OS: "linux", Platform: plat, Kernel: kern, Role: role,
			Cores: cores, MemGB: mem, Disks: demoLinuxDisks(100, 30, dataGB, used, 0.3), CPUBase: 22, CPUAmp: 30, MemBase: 72,
			NetMBps: 12, Conns: 650, Procs: append(procs, demoNodeExpt, demoSSHD, demoSystemd), Anomaly: anomaly}
	}
	f = append(f,
		db("mysql-01", "mysql", demoCentOS, demoKCentOS, "10.10.3.21", 32, 128, 2000, 68, ""),
		db("mysql-02", "mysql", demoCentOS, demoKCentOS, "10.10.3.22", 32, 128, 2000, 64, "io_heavy"),
		db("mysql-03", "mysql", demoCentOS, demoKCentOS, "10.10.3.23", 32, 128, 2000, 61, ""),
		db("pg-01", "pg", demoRocky, demoKRocky, "10.10.3.31", 16, 64, 1000, 52, ""),
		db("pg-02", "pg", demoRocky, demoKRocky, "10.10.3.32", 16, 64, 1000, 49, ""),
	)
	for i := 1; i <= 3; i++ {
		f = append(f, demoHostSpec{Name: fmt.Sprintf("redis-%02d", i), Folder: "demo-f-cache", IP: fmt.Sprintf("10.10.4.%d", 10+i),
			OS: "linux", Platform: demoUbuntu, Kernel: demoKUbuntu, Role: "redis", Cores: 8, MemGB: 64,
			Disks: demoLinuxDisks(100, 33, 200, 22, 0.05), CPUBase: 12, CPUAmp: 18, MemBase: 66 + float64(i)*3, NetMBps: 25, Conns: 2600,
			Procs: []string{"redis-server", "redis_exporter", demoNodeExpt, demoSSHD, demoSystemd}})
	}
	for i := 1; i <= 3; i++ {
		an, used, grow := "", 58.0, 0.6
		if i == 2 {
			an, used, grow = "disk_full", 86, 0.7
		}
		f = append(f, demoHostSpec{Name: fmt.Sprintf("kafka-%02d", i), Folder: "demo-f-mq", IP: fmt.Sprintf("10.10.5.%d", 10+i),
			OS: "linux", Platform: demoRocky, Kernel: demoKRocky, Role: "kafka", Cores: 16, MemGB: 64,
			Disks: demoLinuxDisks(100, 28, 4000, used, grow), CPUBase: 24, CPUAmp: 22, MemBase: 61, NetMBps: 60, Conns: 1400,
			Procs: []string{demoJava, "kafka", "kafka_exporter", demoNodeExpt, demoSSHD, demoSystemd}, Anomaly: an})
	}
	for i := 1; i <= 3; i++ {
		f = append(f, demoHostSpec{Name: fmt.Sprintf("es-%02d", i), Folder: "demo-f-mq", IP: fmt.Sprintf("10.10.5.%d", 20+i),
			OS: "linux", Platform: demoRocky, Kernel: demoKRocky, Role: "es", Cores: 16, MemGB: 64,
			Disks: demoLinuxDisks(100, 31, 3000, 63, 0.4), CPUBase: 34, CPUAmp: 20, MemBase: 78, NetMBps: 22, Conns: 800,
			Procs: []string{demoJava, "elasticsearch", demoNodeExpt, demoSSHD, demoSystemd}})
	}
	for i := 1; i <= 5; i++ {
		f = append(f, demoHostSpec{Name: fmt.Sprintf("k8s-node-%02d", i), Folder: "demo-f-k8s", IP: fmt.Sprintf("10.10.6.%d", 10+i),
			OS: "linux", Platform: demoUbuntu, Kernel: demoKUbuntu, Role: "k8s", Cores: 32, MemGB: 128,
			Disks: demoLinuxDisks(200, 46, 1000, 41, 0.3), CPUBase: 30 + float64(i%3)*6, CPUAmp: 26, MemBase: 63, NetMBps: 35, Conns: 3200,
			Procs: []string{"kubelet", "containerd", "kube-proxy", "calico-node", demoNodeExpt, demoSSHD, demoSystemd}})
	}
	for i := 1; i <= 2; i++ {
		an := ""
		if i == 1 {
			an = "gpu_hot"
		}
		f = append(f, demoHostSpec{Name: fmt.Sprintf("gpu-%02d", i), Folder: "demo-f-gpu", IP: fmt.Sprintf("10.10.7.%d", 10+i),
			OS: "linux", Platform: demoUbuntu, Kernel: demoKUbuntu, Role: "gpu", Cores: 64, MemGB: 512,
			Disks: demoLinuxDisks(500, 35, 8000, 57, 0.5), CPUBase: 38, CPUAmp: 25, MemBase: 55, NetMBps: 80, Conns: 300,
			Procs: []string{"python3", "torchrun", "nvidia-persistenced", "dcgm-exporter", demoSSHD, demoSystemd}, Anomaly: an, GPUs: 4})
	}
	f = append(f,
		demoHostSpec{Name: "test-app-01", Folder: "demo-f-test", IP: "10.20.1.11", OS: "linux", Platform: demoUbuntu, Kernel: demoKUbuntu,
			Role: "test", Cores: 4, MemGB: 8, Disks: demoLinuxDisks(100, 52, 0, 0, 0), CPUBase: 8, CPUAmp: 12, MemBase: 47, NetMBps: 1, Conns: 120,
			Procs: []string{demoJava, "docker", "dockerd", demoSSHD, demoSystemd}},
		demoHostSpec{Name: "test-app-02", Folder: "demo-f-test", IP: "10.20.1.12", OS: "linux", Platform: demoUbuntu, Kernel: demoKUbuntu,
			Role: "test", Cores: 4, MemGB: 8, Disks: demoLinuxDisks(100, 49, 0, 0, 0), CPUBase: 6, CPUAmp: 10, MemBase: 44, NetMBps: 1, Conns: 90,
			Procs: []string{"node", "dockerd", demoSSHD, demoSystemd}},
		demoHostSpec{Name: "test-db-01", Folder: "demo-f-test", IP: "10.20.1.21", OS: "linux", Platform: demoCentOS, Kernel: demoKCentOS,
			Role: "mysql", Cores: 8, MemGB: 16, Disks: demoLinuxDisks(100, 40, 500, 47, 0.1), CPUBase: 10, CPUAmp: 10, MemBase: 61, NetMBps: 2, Conns: 80,
			Procs: []string{"mysqld", demoSSHD, demoSystemd}, Anomaly: "offline"},
		demoHostSpec{Name: "win-ad-01", Folder: "demo-f-office", IP: "10.30.0.10", OS: "windows", Platform: demoWinSrv, Kernel: demoKWinSrv,
			Role: "office", Cores: 4, MemGB: 16, Disks: []demoDiskSpec{{Path: "C:", SizeGB: 120, UsedPct: 58, GrowDay: 0.05}, {Path: "D:", SizeGB: 500, UsedPct: 33, GrowDay: 0.05}},
			CPUBase: 9, CPUAmp: 10, MemBase: 52, NetMBps: 2, Conns: 400, Procs: []string{"lsass.exe", "dns.exe", "svchost.exe", "explorer.exe"}},
		demoHostSpec{Name: "oa-pc-01", Folder: "demo-f-office", IP: "10.30.1.21", OS: "windows", Platform: demoWin11, Kernel: demoKWin11,
			Role: "office", Cores: 8, MemGB: 16, Disks: []demoDiskSpec{{Path: "C:", SizeGB: 512, UsedPct: 61, GrowDay: 0.05}},
			CPUBase: 7, CPUAmp: 25, MemBase: 58, NetMBps: 1, Conns: 180, Procs: []string{"chrome.exe", "WeChat.exe", "explorer.exe", "svchost.exe"}},
		demoHostSpec{Name: "oa-pc-02", Folder: "demo-f-office", IP: "10.30.1.22", OS: "windows", Platform: demoWin11, Kernel: demoKWin11,
			Role: "office", Cores: 8, MemGB: 16, Disks: []demoDiskSpec{{Path: "C:", SizeGB: 512, UsedPct: 47, GrowDay: 0.05}},
			CPUBase: 6, CPUAmp: 20, MemBase: 51, NetMBps: 1, Conns: 150, Procs: []string{"msedge.exe", "OUTLOOK.EXE", "explorer.exe", "svchost.exe"}},
		demoHostSpec{Name: "oa-pc-03", Folder: "demo-f-office", IP: "10.30.1.23", OS: "windows", Platform: demoWin11, Kernel: demoKWin11,
			Role: "office", Cores: 8, MemGB: 16, Disks: []demoDiskSpec{{Path: "C:", SizeGB: 512, UsedPct: 55, GrowDay: 0.05}},
			CPUBase: 6, CPUAmp: 20, MemBase: 49, NetMBps: 1, Conns: 140, Procs: []string{"chrome.exe", "explorer.exe", "svchost.exe"}, Anomaly: "offline"},
	)
	return f
}()

// ---- deterministic pseudo-randomness (backfill and live agree) ----

func demoHash(s string) uint64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// demoRand returns a value in [0,1) for (seed, bucket).
func demoRand(seed uint64, bucket int64) float64 {
	x := seed ^ (uint64(bucket) * 0x9E3779B97F4A7C15)
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return float64(x>>11) / float64(1<<53)
}

func demoClamp(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }

// demoDiurnal is 0 at 04:00 and 1 at 16:00 local time, damped on weekends.
func demoDiurnal(t int64) float64 {
	lt := time.Unix(t, 0)
	hour := float64(lt.Hour()) + float64(lt.Minute())/60
	d := 0.5 - 0.5*math.Cos(2*math.Pi*(hour-4)/24)
	if wd := lt.Weekday(); wd == time.Saturday || wd == time.Sunday {
		d *= 0.65
	}
	return d
}

// demoMetrics renders host h's metrics at time t; epoch is the seeding moment.
func demoMetrics(h demoHostSpec, t, epoch int64) shared.Metrics {
	seed := demoHash(h.Name)
	d := demoDiurnal(t)
	b1 := t / 60  // 1-minute bucket for noise
	b5 := t / 300 // 5-minute bucket for spikes
	n := demoRand(seed, b1)
	n2 := demoRand(seed^0xABCD, b1)

	cpu := h.CPUBase + h.CPUAmp*d + (n-0.5)*8
	if demoRand(seed^0x51, b5) > 0.985 {
		cpu += 20 + 15*n2 // occasional short spike
	}
	mem := h.MemBase + 4*d + (n2-0.5)*2
	switch h.Anomaly {
	case "cpu_hot":
		cpu = 84 + 10*d + (n-0.5)*6
	case "mem_leak":
		// Slow leak with a restart every three days; ~86% at seeding time.
		period := int64(3 * 24 * 3600)
		phase := float64(((t-epoch)+int64(float64(period)*0.85))%period+period) / float64(period)
		phase = math.Mod(phase, 1)
		mem = 52 + 40*phase + (n2-0.5)*1.5
	case "io_heavy":
		cpu += 10
	}
	cpu = demoClamp(cpu, 0.5, 99.5)
	mem = demoClamp(mem, 5, 98.5)

	m := shared.Metrics{CPUPercent: round2(cpu), CPUCores: h.Cores}
	m.MemTotal = uint64(h.MemGB) << 30
	m.MemPercent = round2(mem)
	m.MemUsed = uint64(float64(m.MemTotal) * mem / 100)
	if h.OS == "linux" {
		m.SwapTotal = 4 << 30
		sw := demoClamp((mem-70)*1.5, 0, 60)
		m.SwapPercent = round2(sw)
		m.SwapUsed = uint64(float64(m.SwapTotal) * sw / 100)
	}

	days := float64(t-epoch) / 86400
	var tot, used uint64
	for i, dk := range h.Disks {
		pct := dk.UsedPct + dk.GrowDay*days + (demoRand(seed^uint64(i+7), t/3600)-0.5)*0.2
		if h.Anomaly == "disk_full" && dk.Path == "/data" {
			pct = dk.UsedPct + 5 + dk.GrowDay*days // ~91% at seeding, still growing
		}
		pct = demoClamp(pct, 1, 97.5)
		size := uint64(dk.SizeGB) << 30
		u := uint64(float64(size) * pct / 100)
		m.Disks = append(m.Disks, shared.DiskInfo{Path: dk.Path, Total: size, Used: u, Percent: round2(pct)})
		tot += size
		used += u
	}
	m.DiskTotal, m.DiskUsed = tot, used
	if len(m.Disks) > 0 {
		// Overall usage follows the fullest volume, like the agent's primary-disk rule.
		worst := m.Disks[0].Percent
		for _, dk := range m.Disks {
			worst = math.Max(worst, dk.Percent)
		}
		m.DiskPercent = worst
	}

	traffic := (0.25 + 0.75*d) * (0.85 + 0.3*n)
	m.NetRecvRate = round2(h.NetMBps * 1024 * 1024 * traffic)
	m.NetSentRate = round2(m.NetRecvRate * (0.6 + 0.5*n2))
	conns := float64(h.Conns) * (0.4 + 0.6*d) * (0.9 + 0.2*n)
	if h.Anomaly == "conn_surge" {
		conns = 5400 + 900*d + 300*n
	}
	est := int(conns)
	m.NetConns = est
	m.Conns = []shared.ConnStat{
		{Proto: "tcp", State: "ESTABLISHED", Count: est},
		{Proto: "tcp", State: "TIME_WAIT", Count: int(conns * 0.35)},
		{Proto: "tcp", State: "LISTEN", Count: 12 + int(seed%9)},
		{Proto: "tcp", State: "CLOSE_WAIT", Count: int(conns * 0.01)},
		{Proto: "udp", Count: 8 + int(seed%11)},
	}

	load := float64(h.Cores) * cpu / 100 * (0.85 + 0.3*n2)
	if h.Anomaly == "io_heavy" {
		load += float64(h.Cores) * 0.6
	}
	m.Load1 = round2(load)
	m.Load5 = round2(load * 0.95)
	m.Load15 = round2(load * 0.9)
	m.ProcCount = 180 + int(seed%120) + int(20*n)
	if h.OS == "windows" {
		m.ProcCount += 60
	}
	m.Uptime = uint64(t - (epoch - int64(10+seed%80)*86400))

	ioBase := map[string]float64{"mysql": 60, "pg": 45, "kafka": 80, "es": 55, "redis": 8, "gpu": 120}[h.Role]
	if ioBase == 0 {
		ioBase = 6
	}
	io := ioBase * (0.3 + 0.7*d) * (0.8 + 0.4*n)
	m.DiskReadRate = round2(io * 1024 * 1024 * 0.4)
	m.DiskWriteRate = round2(io * 1024 * 1024 * 0.6)
	m.DiskReadIOPS = round2(io * 18)
	m.DiskWriteIOPS = round2(io * 26)
	util := demoClamp(io/2+5*n, 0.5, 99)
	if h.Anomaly == "io_heavy" {
		util = demoClamp(82+10*d+4*n, 0, 99)
	}
	m.DiskIOUtilPercent = round2(util)

	if h.GPUs > 0 {
		for g := 0; g < h.GPUs; g++ {
			gs := seed ^ uint64(g+101)
			gn := demoRand(gs, b1)
			gu := demoClamp(45+28*demoRand(gs, b5)+(gn-0.5)*8, 0, 100)
			temp := 52 + gu*0.25 + gn*3
			if h.Anomaly == "gpu_hot" && g == 2 {
				temp = 86 + 3*gn
			}
			memTot := uint64(80) << 30
			mp := demoClamp(50+30*demoRand(gs^7, t/1800), 0, 99)
			fan := demoClamp(40+gu*0.5, 0, 100)
			pc := 1 + int(gs%3)
			m.GPUs = append(m.GPUs, shared.GPUInfo{
				Name: "NVIDIA A100-SXM4-80GB", Index: strconv.Itoa(g), UUID: fmt.Sprintf("GPU-%08x-demo-%s-%d", uint32(seed), h.Name, g),
				UtilPercent: round2(gu), UtilMax: round2(math.Min(100, gu+5)), MemTotal: memTot,
				MemUsed: uint64(float64(memTot) * mp / 100), MemFree: uint64(float64(memTot) * (100 - mp) / 100),
				MemPercent: round2(mp), Temp: round2(temp), PowerW: round2(180 + gu*2.2), PowerLimitW: 400,
				FanPercent: &fan, SMClockMHz: 1410, SMClockMaxMHz: 1410, ProcCount: &pc,
			})
		}
	}
	m.ProcessNames = append([]string(nil), h.Procs...)
	return m
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// ---- logs ----

// demoLogTemplates: verbs take, in order, a small (1-97), a large (100-9099)
// and a medium (10-309) number; a template uses only as many as it needs.
var demoLogTemplates = map[string][][3]string{ // level, source, message
	"web": {
		{"info", "/var/log/nginx/access.log", `10.10.0.%d - - "GET /api/v2/products/%d HTTP/1.1" 200 %d4 "-" "Mozilla/5.0"`},
		{"info", "/var/log/nginx/access.log", `10.10.0.%d - - "POST /api/v2/orders HTTP/1.1" 201 %d "-" "okhttp/4.12"`},
		{"warn", "/var/log/nginx/error.log", `upstream response time 2.%ds exceeds threshold, request #%d, upstream "http://10.10.2.11:8080/api/v2/cart"`},
		{"error", "/var/log/nginx/error.log", `connect() failed (111: Connection refused) while connecting to upstream, client: 10.10.0.%d, request #%d, upstream "http://10.10.2.13:8080/api/v2/pay"`},
	},
	"app": {
		{"info", "/opt/app/logs/app.log", `INFO  [http-nio-8080-exec-%d] c.d.order.OrderController - order created id=ORD%d amount=%d.00`},
		{"info", "/opt/app/logs/app.log", `INFO  [scheduler-%d] c.d.job.SettleJob - settlement batch finished rows=%d cost=%dms`},
		{"warn", "/opt/app/logs/app.log", `WARN  [http-nio-8080-exec-%d] c.d.client.PayClient - payment gateway slow response %dms, traceId=8f3a%d`},
		{"error", "/opt/app/logs/app.log", `ERROR [http-nio-8080-exec-%d] c.d.dao.OrderMapper - HikariPool-1 - Connection is not available, request timed out after 30000ms`},
	},
	"mysql": {
		{"info", "/var/log/mysql/mysqld.log", `[Note] InnoDB: Buffer pool(s) load completed, thread %d, pages %d, %dms`},
		{"warn", "/var/log/mysql/slow.log", `# Query_time: %d.42  Lock_time: 0.000%d Rows_sent: %d  SELECT * FROM t_order WHERE create_time > ? ORDER BY id`},
		{"error", "/var/log/mysql/mysqld.log", `[ERROR] Slave SQL for channel '': Error 'Lock wait timeout exceeded; try restarting transaction' on query, Error_code: 1205 (thread %d, pos %d)`},
	},
	"pg": {
		{"info", "postgresql", `checkpoint complete: wrote %d buffers (0.%d%%); 0 WAL file(s) added, 1 removed, 0 recycled`},
		{"warn", "postgresql", `pid=%d duration: %d.512 ms  statement: SELECT u.* FROM users u JOIN orders o ON o.uid=u.id WHERE o.status=1 LIMIT %d`},
		{"error", "postgresql", `FATAL:  remaining connection slots are reserved for non-replication superuser connections`},
	},
	"redis": {
		{"info", "/var/log/redis/redis.log", `Background saving started by pid %d, keys=%d, changes=%d`},
		{"warn", "/var/log/redis/redis.log", `Client id=%d addr=10.10.2.11:52344 cmd=keys took %dms, consider SCAN`},
	},
	"kafka": {
		{"info", "/opt/kafka/logs/server.log", `[Log partition=orders-%d, dir=/data/kafka] Rolled new log segment at offset %d in %d ms`},
		{"warn", "/opt/kafka/logs/server.log", `[ReplicaFetcher replicaId=2, leaderId=1, fetcherId=%d] Error in response for fetch request, lag=%d`},
	},
	"es": {
		{"info", "/var/log/elasticsearch/cluster.log", `[o.e.m.j.JvmGcMonitorService] [gc][young][%d] duration [%dms], collections [1]/[1.1s]`},
		{"warn", "/var/log/elasticsearch/cluster.log", `[o.e.m.j.JvmGcMonitorService] [gc][old][%d] duration [%dms], collections [1]/[12.3s]`},
	},
	"k8s": {
		{"info", "journald:kubelet", `SyncLoop (PLEG): event for pod "default/order-api-7d9f%d" ContainerStarted`},
		{"warn", "journald:kubelet", `Eviction manager: attempting to reclaim ephemeral-storage, pod logging/fluentd-%d`},
		{"error", "journald:kubelet", `Back-off restarting failed container payment-worker in pod payment-worker-%d, exit code 137`},
	},
	"gpu": {
		{"info", "/data/train/logs/train.log", `epoch %d step %d loss=0.%d lr=3e-5 throughput=812 samples/s`},
		{"warn", "journald:nvidia-persistenced", `GPU2 temperature approaching slowdown threshold, fan %d%%`},
	},
	"office": {
		{"info", "eventlog:System", `Event 7036: The Windows Update service entered the running state`},
		{"warn", "eventlog:System", `Event 1014: Name resolution for the name intranet.corp.local timed out after none of the configured DNS servers responded`},
	},
	"test": {
		{"info", "docker:ci-runner", `job #%d finished: %d tests passed in %ds`},
		{"warn", "docker:ci-runner", `job #%d flaky test retried 2 times, total %ds`},
	},
}

// demoLogLine renders one log line for h at t; k selects the template.
func demoLogLine(h demoHostSpec, t int64, k uint64) shared.LogLine {
	role := h.Role
	tpls := demoLogTemplates[role]
	if len(tpls) == 0 {
		tpls = demoLogTemplates["test"]
	}
	r := demoRand(demoHash(h.Name)^k, t)
	// Mostly info, some warn, few errors; anomalous hosts are noisier.
	errBias := 0.0
	if h.Anomaly != "" {
		errBias = 0.12
	}
	want := "info"
	switch {
	case r < 0.04+errBias:
		want = "error"
	case r < 0.18+errBias:
		want = "warn"
	}
	var pick [3]string
	for i := range tpls {
		c := tpls[(int(k)+i)%len(tpls)]
		if c[0] == want {
			pick = c
			break
		}
	}
	if pick[0] == "" {
		pick = tpls[int(k)%len(tpls)]
	}
	a := 1 + int(k%97)
	b := 100 + int((k/97)%9000)
	c := 10 + int((k/7)%300)
	args := []any{a, b, c}
	if n := strings.Count(pick[2], "%d"); n < len(args) {
		args = args[:n]
	}
	return shared.LogLine{Ts: t, Source: pick[1], Level: pick[0], Message: fmt.Sprintf(pick[2], args...)}
}

// ---- seeding ----

func demoSeedEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("AIOPS_DEMO_SEED")))
	return v != "0" && v != "false" && v != "off"
}

// startDemoSeed seeds the demo estate and starts the live simulation.
func (s *Server) startDemoSeed(dataDir string) {
	if s == nil || s.cfg == nil || s.store == nil || !demoSeedEnabled() {
		return
	}
	marker := filepath.Join(dataDir, demoSeedMarker)
	epoch, firstRun := readDemoSeedMarker(marker)
	s.seedDemoConfig()
	s.registerDemoHosts(epoch, firstRun)
	if firstRun {
		s.seedDemoHistory(epoch)
		if err := os.WriteFile(marker, []byte(strconv.FormatInt(epoch, 10)+"\n"), 0o600); err != nil {
			slog.Warn("demo seed: writing marker failed", "path", marker, "err", err)
		}
	}
	go s.runDemoSimulation(epoch)
	if firstRun && s.vm != nil && s.vm.enabled() {
		go s.backfillDemoMetrics(epoch)
	}
	slog.Info("demo seed ready", "hosts", len(demoFleet), "first_run", firstRun)
}

func readDemoSeedMarker(path string) (int64, bool) {
	raw, err := os.ReadFile(path)
	if err == nil {
		if v, perr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); perr == nil && v > 0 {
			return v, false
		}
	}
	return time.Now().Unix(), true
}

func (s *Server) seedDemoConfig() {
	cs := s.cfg
	// Asset tree: add the demo folders next to whatever already exists.
	folders, _ := cs.hostFoldersSnapshot()
	if findFolderNode(folders, demoFolderProd) == nil {
		if err := cs.setHostFoldersTree(append(folders, demoFolders...)); err != nil {
			slog.Warn("demo seed: folders", "err", err)
		}
	}
	byFolder := map[string][]string{}
	for _, h := range demoFleet {
		byFolder[h.Folder] = append(byFolder[h.Folder], h.id())
	}
	for fid, ids := range byFolder {
		if err := cs.assignHostFoldersBatch(ids, fid); err != nil {
			slog.Warn("demo seed: assign folder", "folder", fid, "err", err)
		}
	}

	for _, u := range []struct{ name, display, role string }{
		{"zhangwei", "张伟", RoleOperator}, {"lina", "李娜", RoleOperator},
		{"wangqiang", "王强", RoleOperator}, {"chenjing", "陈静", RoleViewer},
	} {
		if _, ok := cs.UserByName(u.name); !ok {
			_ = cs.CreateUser(u.name, generateRandomPassword(), u.display, u.name+"@example.com", u.role)
		}
	}

	checks := []CustomCheck{
		{ID: "demo-chk-console", Name: "运维控制台健康检查", Type: "http", Target: "http://127.0.0.1:8529/healthz", IntervalSec: 60, Level: "critical", Enabled: true},
		{ID: "demo-chk-baidu", Name: "外网连通性 · 百度", Type: "http", Target: "https://www.baidu.com", IntervalSec: 60, Level: "warning", Enabled: true},
		{ID: "demo-chk-github", Name: "代码托管 · GitHub", Type: "http", Target: "https://github.com", IntervalSec: 120, Level: "warning", Enabled: true},
		{ID: "demo-chk-dns", Name: "DNS 解析 · www.qq.com", Type: "dns", Target: "www.qq.com", DNSType: "A", IntervalSec: 120, Level: "warning", Enabled: true},
		{ID: "demo-chk-pg", Name: "平台数据库 PostgreSQL 端口", Type: "tcp", Target: "postgres:5432", IntervalSec: 60, Level: "critical", Enabled: true},
		{ID: "demo-chk-vm", Name: "时序库 VictoriaMetrics 端口", Type: "tcp", Target: "victoriametrics:8428", IntervalSec: 60, Level: "critical", Enabled: true},
		{ID: "demo-chk-nginx", Name: "web-01 · nginx 进程存活", Type: "process", Target: "demo-web-01/nginx", IntervalSec: 60, Level: "critical", Enabled: true},
		{ID: "demo-chk-legacy-crm", Name: "旧版 CRM 数据库 (已下线待清理)", Type: "tcp", Target: "10.10.3.99:3306", IntervalSec: 120, Level: "warning", Enabled: true},
	}
	have := map[string]bool{}
	for _, c := range cs.Checks() {
		have[c.ID] = true
	}
	for _, c := range checks {
		if !have[c.ID] {
			if _, err := cs.UpsertCheck(c); err != nil {
				slog.Warn("demo seed: check", "id", c.ID, "err", err)
			}
		}
	}

	now := time.Now().Unix()
	slos := []SLO{
		{ID: "demo-slo-console", Name: "运维控制台可用性", Enabled: true, SourceType: "check", CheckID: "demo-chk-console", Target: 99.9, WindowDays: 30},
		{ID: "demo-slo-web-cpu", Name: "Web 前端 web-01 CPU < 80%", Enabled: true, SourceType: "metric", HostID: "demo-web-01", Metric: "cpu_percent", Comparator: "<", Threshold: 80, Target: 99, WindowDays: 7},
		{ID: "demo-slo-pay-mem", Name: "支付服务 app-03 内存 < 85%", Enabled: true, SourceType: "metric", HostID: "demo-app-03", Metric: "mem_percent", Comparator: "<", Threshold: 85, Target: 99.5, WindowDays: 7},
		{ID: "demo-slo-orderdb-disk", Name: "订单库 mysql-01 磁盘 < 85%", Enabled: true, SourceType: "metric", HostID: "demo-mysql-01", Metric: "disk_percent", Comparator: "<", Threshold: 85, Target: 99, WindowDays: 30},
	}
	haveSLO := map[string]bool{}
	for _, x := range cs.SLOs() {
		haveSLO[x.ID] = true
	}
	for _, x := range slos {
		if !haveSLO[x.ID] {
			x.CreatedAt, x.UpdatedAt = now, now
			if _, err := cs.UpsertSLO(x); err != nil {
				slog.Warn("demo seed: slo", "id", x.ID, "err", err)
			}
		}
	}

	edges := []TopologyEdge{
		{ID: "demo-topo-1", From: "host:demo-web-01", To: "host:demo-app-01", Kind: "depends_on", Note: "订单 API"},
		{ID: "demo-topo-2", From: "host:demo-web-02", To: "host:demo-app-02", Kind: "depends_on", Note: "订单 API"},
		{ID: "demo-topo-3", From: "host:demo-web-03", To: "host:demo-app-03", Kind: "depends_on", Note: "支付 API"},
		{ID: "demo-topo-4", From: "host:demo-web-04", To: "host:demo-app-05", Kind: "depends_on", Note: "用户中心"},
		{ID: "demo-topo-5", From: "host:demo-app-01", To: "host:demo-mysql-01", Kind: "depends_on", Note: "订单库主库"},
		{ID: "demo-topo-6", From: "host:demo-app-02", To: "host:demo-mysql-01", Kind: "depends_on", Note: "订单库主库"},
		{ID: "demo-topo-7", From: "host:demo-app-01", To: "host:demo-redis-01", Kind: "talks_to", Note: "购物车缓存"},
		{ID: "demo-topo-8", From: "host:demo-app-03", To: "host:demo-mysql-02", Kind: "depends_on", Note: "支付库"},
		{ID: "demo-topo-9", From: "host:demo-app-03", To: "host:demo-kafka-01", Kind: "talks_to", Note: "支付结果消息"},
		{ID: "demo-topo-10", From: "host:demo-app-04", To: "host:demo-kafka-02", Kind: "talks_to", Note: "对账消息"},
		{ID: "demo-topo-11", From: "host:demo-app-05", To: "host:demo-pg-01", Kind: "depends_on", Note: "用户库"},
		{ID: "demo-topo-12", From: "host:demo-app-05", To: "host:demo-redis-02", Kind: "talks_to", Note: "会话缓存"},
		{ID: "demo-topo-13", From: "host:demo-app-07", To: "host:demo-es-01", Kind: "depends_on", Note: "商品搜索"},
		{ID: "demo-topo-14", From: "host:demo-app-08", To: "host:demo-app-01", Kind: "talks_to", Note: "API 网关路由"},
		{ID: "demo-topo-15", From: "host:demo-mysql-02", To: "host:demo-mysql-03", Kind: "talks_to", Note: "主从复制"},
		{ID: "demo-topo-16", From: "host:demo-app-07", To: "host:demo-k8s-node-01", Kind: "runs_on", Note: "search-api Deployment"},
	}
	haveEdge := map[string]bool{}
	for _, e := range cs.TopologyEdges() {
		haveEdge[e.ID] = true
	}
	for _, e := range edges {
		if !haveEdge[e.ID] {
			if _, err := cs.UpsertTopologyEdge(e); err != nil {
				slog.Warn("demo seed: topology", "id", e.ID, "err", err)
			}
		}
	}

	svcs := []BusinessService{
		{ID: "demo-svc-mall", Name: "电商交易平台", Owner: "zhangwei", Env: "prod", Description: "面向 C 端的交易主链路", ChildIDs: []string{"demo-svc-order", "demo-svc-pay", "demo-svc-user"}},
		{ID: "demo-svc-order", Name: "订单服务", Owner: "zhangwei", Env: "prod", Description: "下单、订单查询与履约", HostIDs: []string{"demo-web-01", "demo-web-02", "demo-app-01", "demo-app-02", "demo-mysql-01", "demo-redis-01"}},
		{ID: "demo-svc-pay", Name: "支付服务", Owner: "lina", Env: "prod", Description: "支付、退款与对账", HostIDs: []string{"demo-web-03", "demo-app-03", "demo-app-04", "demo-mysql-02", "demo-mysql-03", "demo-kafka-01"}},
		{ID: "demo-svc-user", Name: "用户中心", Owner: "wangqiang", Env: "prod", Description: "注册登录、会员与会话", HostIDs: []string{"demo-web-04", "demo-app-05", "demo-app-06", "demo-pg-01", "demo-redis-02"}},
		{ID: "demo-svc-data", Name: "日志与搜索平台", Owner: "lina", Env: "prod", Description: "Kafka 消息总线与 Elasticsearch 检索", HostIDs: []string{"demo-kafka-01", "demo-kafka-02", "demo-kafka-03", "demo-es-01", "demo-es-02", "demo-es-03"}},
		{ID: "demo-svc-k8s", Name: "容器平台", Owner: "wangqiang", Env: "prod", Description: "生产 Kubernetes 集群", HostIDs: []string{"demo-k8s-node-01", "demo-k8s-node-02", "demo-k8s-node-03", "demo-k8s-node-04", "demo-k8s-node-05"}},
		{ID: "demo-svc-ai", Name: "AI 训练平台", Owner: "chenjing", Env: "prod", Description: "大模型微调与推理", HostIDs: []string{"demo-gpu-01", "demo-gpu-02"}},
	}
	haveSvc := map[string]bool{}
	for _, x := range cs.BusinessServices() {
		haveSvc[x.ID] = true
	}
	for _, x := range svcs {
		if !haveSvc[x.ID] {
			if _, err := cs.UpsertBusinessService(x); err != nil {
				slog.Warn("demo seed: business service", "id", x.ID, "err", err)
			}
		}
	}
}

// demoReport builds one report for h at t.
func demoReport(h demoHostSpec, t, epoch int64) shared.Report {
	return shared.Report{
		HostID: h.id(), Hostname: h.Name, OS: h.OS, Platform: h.Platform, Arch: "amd64", IP: h.IP,
		Kernel: h.Kernel, Category: demoFolderName(h.Folder), FolderID: h.Folder, AgentVersion: demoAgentVersion,
		Fingerprint: h.fingerprint(), Metrics: demoMetrics(h, t, epoch),
	}
}

func demoFolderName(id string) string {
	if n := findFolderNode(demoFolders, id); n != nil {
		return n.Name
	}
	return ""
}

// registerDemoHosts registers every simulated host. On the first run the
// "offline" hosts report once and are then aged so they show as offline.
func (s *Server) registerDemoHosts(epoch int64, firstRun bool) {
	for _, h := range demoFleet {
		s.store.RegisterHost(h.id(), h.Name, h.fingerprint())
		if h.Anomaly != "offline" || !firstRun {
			continue
		}
		last := epoch - 3*3600 - int64(demoHash(h.Name)%3600)
		s.store.UpsertAuthenticated(demoReport(h, last, epoch), h.fingerprint())
		s.store.mu.Lock()
		if hh, ok := s.store.hosts[h.id()]; ok {
			hh.LastSeen = last
		}
		s.store.mu.Unlock()
	}
}

// runDemoSimulation reports live metrics, logs and events for the online hosts.
func (s *Server) runDemoSimulation(epoch int64) {
	tick := time.NewTicker(demoReportInterval)
	defer tick.Stop()
	var cycle uint64
	for {
		now := time.Now().Unix()
		for _, h := range demoFleet {
			if h.Anomaly == "offline" {
				continue
			}
			rep := demoReport(h, now, epoch)
			if h.Anomaly != "" && demoRand(demoHash(h.Name)^0xE7, now/600) > 0.9 && now%600 < int64(demoReportInterval/time.Second) {
				rep.Events = []shared.Event{{Timestamp: now, Level: "warning", Source: "anomaly_detector", Message: demoAnomalyEvent(h)}}
			}
			if _, ok := s.store.UpsertAuthenticated(rep, h.fingerprint()); !ok {
				continue // deleted by an operator: respect it
			}
			if s.vm != nil {
				s.vm.enqueue(h.id(), h.Name, s.effectiveCategory(h.id()), now, rep.Metrics)
			}
			if s.logs != nil && demoRand(demoHash(h.Name)^cycle, now) < 0.45 {
				s.logs.ingest(h.id(), h.Name, []shared.LogLine{demoLogLine(h, now, cycle*131+demoHash(h.Name)%1000)})
			}
		}
		cycle++
		<-tick.C
	}
}

func demoAnomalyEvent(h demoHostSpec) string {
	switch h.Anomaly {
	case "cpu_hot":
		return "CPU 持续高负载：nginx worker 进程合计占用超过 85%，疑似流量突增或回源慢"
	case "mem_leak":
		return "内存使用持续单调上升（近 6 小时 +7%），疑似 JVM 堆外内存泄漏"
	case "disk_full":
		return "/data 分区按当前写入速率预计 3 天内写满（Kafka 日志保留期过长）"
	case "io_heavy":
		return "磁盘 IO 利用率持续 >80%，慢查询数量上升"
	case "conn_surge":
		return "TCP ESTABLISHED 连接数超过 5000，存在大量长连接未释放"
	case "gpu_hot":
		return "GPU2 温度达到 86°C，接近降频阈值"
	}
	return "检测到指标异常波动"
}

// backfillDemoMetrics writes the history into VictoriaMetrics: 5-minute
// points for the past week and 1-minute points for the last six hours.
func (s *Server) backfillDemoMetrics(epoch int64) {
	start := time.Now()
	written := 0
	for _, h := range demoFleet {
		end := epoch
		if h.Anomaly == "offline" {
			end = epoch - 3*3600
		}
		cat := s.effectiveCategory(h.id())
		fine := end - 6*3600
		for t := end - demoHistoryDays*86400; t < end; {
			for s.vm != nil && len(s.vm.ch) > demoVMQueueHighMark {
				time.Sleep(50 * time.Millisecond)
			}
			m := demoMetrics(h, t, epoch)
			m.ProcessNames = nil
			s.vm.enqueue(h.id(), h.Name, cat, t, m)
			written++
			if t < fine {
				t += 300
			} else {
				t += 60
			}
		}
	}
	slog.Info("demo seed: metrics history written", "samples", written, "took", time.Since(start).Round(time.Second))
}

// seedDemoHistory writes the one-off history: incidents, work orders, logs.
func (s *Server) seedDemoHistory(epoch int64) {
	if s.logs != nil {
		for _, h := range demoFleet {
			end := epoch
			if h.Anomaly == "offline" {
				end = epoch - 3*3600
			}
			var lines []shared.LogLine
			for i := uint64(0); i < 60; i++ {
				t := end - int64(demoRand(demoHash(h.Name)^i, 1)*86400)
				lines = append(lines, demoLogLine(h, t, i*977+demoHash(h.Name)%977))
			}
			sortLogLines(lines)
			s.logs.ingest(h.id(), h.Name, lines)
		}
	}
	s.seedDemoIncidents(epoch)
	s.seedDemoTickets(epoch)
	s.store.MarkDirty()
}

func sortLogLines(lines []shared.LogLine) {
	for i := 1; i < len(lines); i++ {
		for j := i; j > 0 && lines[j].Ts < lines[j-1].Ts; j-- {
			lines[j], lines[j-1] = lines[j-1], lines[j]
		}
	}
}

type demoIncidentSpec struct {
	host, title, sev, typ  string
	agoMin, ackMin, fixMin int // created ago; ack / resolve after creation (0 = not yet)
	assignee               string
	notes                  []string
}

func (s *Server) seedDemoIncidents(epoch int64) {
	if s.incidents == nil {
		return
	}
	specs := []demoIncidentSpec{
		{"web-03", "web-03 CPU 使用率持续超过 90%", "critical", "cpu", 6*1440 + 320, 4, 38, "zhangwei", []string{"定位到促销活动流量突增，nginx 回源超时导致 worker 堆积", "临时扩容 2 台 Web 节点并开启静态资源 CDN 回源缓存，CPU 回落至 55%"}},
		{"mysql-02", "mysql-02 慢查询激增，主从复制延迟 35s", "critical", "diskio", 5*1440 + 610, 6, 52, "lina", []string{"t_payment 缺少 (merchant_id, create_time) 联合索引，对账任务全表扫描", "在线 DDL 补齐索引后慢查询由 1200/min 降至 8/min，复制延迟恢复 0s"}},
		{"redis-02", "redis-02 内存使用率 92%，接近 maxmemory", "warning", "memory", 5*1440 + 75, 12, 95, "wangqiang", []string{"会话 key 未设置 TTL，存量 1800 万", "补充 7 天 TTL 并调整淘汰策略为 volatile-lru"}},
		{"app-03", "支付服务 P95 延迟升高至 1.8s", "critical", "custom", 4*1440 + 900, 3, 41, "lina", []string{"第三方支付网关响应变慢，连接池耗尽", "连接池 50→120，增加熔断与降级开关，P95 恢复至 210ms"}},
		{"k8s-node-04", "k8s-node-04 NotReady，12 个 Pod 被驱逐", "critical", "offline", 4*1440 + 200, 2, 27, "wangqiang", []string{"节点 ephemeral-storage 被 fluentd 缓冲写满触发驱逐", "清理缓冲并限制 fluentd buffer 上限 2G，节点恢复 Ready"}},
		{"es-02", "es-02 JVM Old GC 停顿 12s", "warning", "custom", 3*1440 + 500, 20, 130, "lina", []string{"大聚合查询导致堆内存紧张，heap 使用 93%", "限制 terms 聚合 size，并将堆从 16G 调整至 24G"}},
		{"web-02", "nginx 5xx 错误率 3.2%", "warning", "custom", 3*1440 + 60, 9, 33, "zhangwei", []string{"灰度发布的 order-api v2.14.0 存在空指针，回滚后恢复"}},
		{"app-05", "app-05 OOM Killer 终止 java 进程", "critical", "memory", 2*1440 + 700, 5, 22, "wangqiang", []string{"-Xmx 配置为物理内存的 90%，未给堆外与系统留余量", "调整为 -Xmx20g 并开启 NMT 观察"}},
		{"", "证书将在 12 天后过期：api.demo-mall.com", "info", "", 2*1440 + 30, 60, 300, "zhangwei", []string{"已通过 ACME 自动续期，新证书有效期至明年"}},
	}
	byName := map[string]demoHostSpec{}
	for _, h := range demoFleet {
		byName[h.Name] = h
	}
	m := s.incidents
	m.mu.Lock()
	for _, sp := range specs {
		created := epoch - int64(sp.agoMin)*60
		hostID, hostname := "", ""
		if h, ok := byName[sp.host]; ok {
			hostID, hostname = h.id(), h.Name
		}
		m.nextID++
		inc := Incident{ID: m.nextID, Title: sp.title, Severity: sp.sev, Status: "open", Source: "alert",
			HostID: hostID, Hostname: hostname, Type: sp.typ, Assignee: sp.assignee, CreatedAt: created}
		if sp.host == "" {
			inc.Source = "manual"
		}
		if hostID != "" {
			inc.Links = mergeOpsLinks(inc.Links, hostOpsLink(hostID, hostname))
		}
		inc.Timeline = append(inc.Timeline, IncidentEvent{Ts: created, Kind: "created", Actor: inc.Source, Text: sp.title})
		t := created
		if sp.ackMin > 0 {
			t = created + int64(sp.ackMin)*60
			inc.Status, inc.AckedAt = "acknowledged", t
			inc.Timeline = append(inc.Timeline, IncidentEvent{Ts: t, Kind: "acked", Actor: sp.assignee, Text: "已认领，开始排查"})
		}
		for i, note := range sp.notes {
			nt := t + int64(i+1)*int64(maxInt(1, (sp.fixMin-sp.ackMin)/(len(sp.notes)+1)))*60
			if sp.fixMin == 0 {
				nt = t + int64(i+1)*5*60
			}
			inc.Timeline = append(inc.Timeline, IncidentEvent{Ts: nt, Kind: "comment", Actor: sp.assignee, Text: note})
		}
		if sp.fixMin > 0 {
			rt := created + int64(sp.fixMin)*60
			inc.Status, inc.ResolvedAt = "resolved", rt
			inc.Timeline = append(inc.Timeline, IncidentEvent{Ts: rt, Kind: "resolved", Actor: sp.assignee, Text: "指标恢复正常，事件关闭"})
		}
		m.incidents = append(m.incidents, inc)
	}
	m.trimLocked()
	m.mu.Unlock()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (s *Server) seedDemoTickets(epoch int64) {
	if s.tickets == nil {
		return
	}
	type tk struct {
		title, desc, kind, prio, status, assignee, reporter string
		agoH                                                int
		comments                                            []string
	}
	specs := []tk{
		{"【复盘】支付服务 P95 延迟升高", "4 天前支付 P95 升至 1.8s，需输出复盘报告与改进项", "incident", "p1", "resolved", "lina", "zhangwei", 92, []string{"复盘会已召开，改进项：连接池动态扩容、网关熔断", "改进项全部上线，关闭"}},
		{"申请扩容 kafka-02 数据盘 4T → 6T", "/data 使用率 88% 且持续增长，申请扩容", "service_request", "p2", "in_progress", "wangqiang", "lina", 30, []string{"已提交云盘扩容，等待维护窗口（周四 23:00）"}},
		{"web-03 内核升级至 5.15.0-112", "修复 CVE-2024-1086，需滚动重启", "task", "p3", "open", "zhangwei", "zhangwei", 20, nil},
		{"新员工入职：开通 VPN 与堡垒机账号", "研发部 3 名新同事，需开通 VPN、堡垒机及 GitLab 权限", "service_request", "p3", "closed", "chenjing", "lina", 120, []string{"账号已开通并发送初始密码"}},
		{"Kafka 集群分区再均衡", "新增 broker 后 orders topic 分区分布不均", "task", "p3", "in_progress", "lina", "wangqiang", 50, []string{"已生成 reassignment 计划，分批执行中（3/8）"}},
		{"Redis maxmemory 淘汰策略调整", "会话缓存改为 volatile-lru 并补齐 TTL", "task", "p2", "resolved", "wangqiang", "wangqiang", 110, []string{"已在 redis-01~03 完成变更并观察 24h"}},
		{"办公网打印机无法连接", "3 楼东侧打印机 IP 冲突", "service_request", "p4", "resolved", "chenjing", "chenjing", 70, []string{"已绑定静态 IP，恢复"}},
		{"k8s-node-04 硬件巡检", "NotReady 事件后安排硬件巡检，检查磁盘 SMART", "incident", "p2", "open", "wangqiang", "zhangwei", 8, nil},
		{"ES 索引生命周期策略配置", "日志索引按 7 天 hot / 30 天 warm / 90 天删除", "task", "p3", "open", "lina", "lina", 15, nil},
		{"季度灾备演练：订单库主从切换", "计划下周三 22:00 进行 mysql-01 → mysql-03 切换演练", "task", "p2", "open", "zhangwei", "zhangwei", 4, nil},
	}
	for i, sp := range specs {
		created := epoch - int64(sp.agoH)*3600
		t, err := s.tickets.Create(Ticket{Title: sp.title, Description: sp.desc, Kind: sp.kind, Priority: sp.prio, Assignee: sp.assignee, Source: "manual"}, sp.reporter)
		if err != nil {
			continue
		}
		status, comments, idx := sp.status, sp.comments, i
		s.tickets.ApplyPostCreate(t.ID, func(x *Ticket) {
			x.Status = status
			x.Assignee = sp.assignee
			x.CreatedAt = created
			last := created
			for j, c := range comments {
				last = created + int64(j+1)*int64(3600+idx*600)
				x.Comments = append(x.Comments, TicketComment{Ts: last, Author: sp.assignee, Text: c})
			}
			if sp.title == "季度灾备演练：订单库主从切换" {
				x.DueAt = epoch + 5*86400
			}
		})
		// ApplyPostCreate stamps UpdatedAt with now; pull it back to the last activity.
		s.tickets.mu.Lock()
		if x := s.tickets.find(t.ID); x != nil {
			x.UpdatedAt = created
			if n := len(x.Comments); n > 0 {
				x.UpdatedAt = x.Comments[n-1].Ts
			}
		}
		s.tickets.mu.Unlock()
	}
}
