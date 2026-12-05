# 演示环境部署（Demo）

面向公网的演示站点：登录页展示共享演示账号，服务端自动生成模拟数据。目标机上**不放源码**，只放镜像、`docker-compose.yml`、`.env` 与数据目录。

## 演示模式开关（服务端环境变量）

| 变量 | 说明 |
| --- | --- |
| `AIOPS_DEMO_USER` / `AIOPS_DEMO_PASSWORD` | 开启演示模式。登录页展示该账号，每次启动重置密码；该账号不能改密码、资料、二次验证与终端密码，也不受按账号的登录锁定（仍有按 IP 限流）。 |
| `AIOPS_DEMO_ROLE` | 演示账号角色：`operator`（默认）/ `viewer`（只读）/ `admin`。 |
| `AIOPS_DEMO_SEED` | 默认开启；`0` 关闭模拟数据。 |
| `AIOPS_TRUST_PROXY` / `AIOPS_PUBLIC_URL` | 放在反向代理后时开启，取访客真实 IP，并让 Agent 安装命令使用公网地址。 |

演示模式下，出厂的 admin/admin 会在启动时换成随机密码，写入 `data/.admin_initial_password`（仅 root 可读），首次登录需修改。

模拟数据：42 台主机（资产树分组、7 天历史曲线、实时上报）、日志、拨测、SLO、依赖拓扑、业务服务、历史事件与工单。几台主机持续处于异常状态，告警和事件页始终有内容。配置类对象按固定 ID 补齐，历史只写一次（`data/.demo_seed` 记录时间点），重启不会重复。

## 构建与部署

在开发机交叉编译，只把二进制传到目标机构建镜像：

```bash
V=v0.20.52-demo; OUT=build/demo; mkdir -p $OUT/dist
cp config.example.yaml cmd/agent/config_example.yaml
export CGO_ENABLED=0 GOFLAGS=-mod=vendor LD="-s -w -X main.appVersion=$V"
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$LD" -o $OUT/aiops-server ./cmd/server
GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$LD" -o $OUT/aiops-agent ./cmd/agent
cp $OUT/aiops-agent $OUT/dist/aiops-agent-linux-amd64   # 其余平台的 Agent 同理放进 dist/
cp config.example.yaml $OUT/dist/
tar -cf $OUT/plugins.tar plugins            # 文本文件需为 LF 换行
tr -d '\r' < docker/agent-entrypoint.sh > $OUT/agent-entrypoint.sh
cp deploy/demo/Dockerfile.* $OUT/
```

目标机（构建完立即删除构建目录）：

```bash
cd /opt/aiops-demo/.build   # 上传并解压 $OUT 的内容
docker build -f Dockerfile.server -t aiops-server:v0.20.52-demo .
docker build -f Dockerfile.agent  -t aiops-agent:v0.20.52-demo .
cd /opt/aiops-demo && rm -rf .build
docker compose up -d
```

`.env`（权限 600）需要：`AIOPS_IMAGE_TAG`、`POSTGRES_PASSWORD`、`AIOPS_SECRET_KEY`、`AIOPS_INSTALL_TOKEN`、`AIOPS_DEMO_USER`、`AIOPS_DEMO_PASSWORD`、`AIOPS_DEMO_ROLE`、`AIOPS_PUBLIC_URL`。密钥用随机值生成，可参考 `scripts/secure-compose.sh`。

服务端口只绑定 `127.0.0.1:8529`，对外由 1Panel（OpenResty）反代并提供 HTTPS。
