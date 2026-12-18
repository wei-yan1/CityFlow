# 本地开发

## 前置条件

- Go 1.26 或兼容版本
- Docker Desktop（需要本地 MySQL、MongoDB、Redis、RabbitMQ/Kafka 时使用；PostGIS 仅作为地图导入源保留）
- PowerShell 7、curl 或其他 HTTP 调试工具
- 需要生成或修改 go-zero 契约时安装 goctl 1.7.x（当前已验证 `1.7.3`）

## 微服务模式（默认）

CityFlow 默认运行 Gateway（go-zero REST/WSS）和 Identity、Discovery、Reaction、Task、Payment、Promotion、Tracking（go-zero zRPC）七个业务服务，共八个进程；站内收件箱是 Task 内的 `inbox` 模块。Gateway 直接提供页面和静态资源；先启动依赖，再一键构建并启动全部进程：

```powershell
.\scripts\microservices\start-local.ps1 -Build
```

访问 <http://localhost:8087/login>。Gateway 是浏览器入口，未匹配的 API 直接返回 404。启动脚本先声明 MQ 拓扑，再等各 gRPC 端口（`8090`、`8091`、`8092`、`8094`、`8095`、`8097`、`8098`）和 Tracking WSS（`8093`）就绪；全部通过后才监听 `8087`。停止本地进程但保留 Docker：

```powershell
.\scripts\microservices\stop-local.ps1
```

服务目录按 goctl 官方结构组织：`app/gateway/cmd/api`、`app/identity/cmd/rpc`、`app/discovery/cmd/rpc`、`app/reaction/cmd/rpc`、`app/task/cmd/rpc`、`app/payment/cmd/rpc`、`app/promotion/cmd/rpc`、`app/tracking/cmd/rpc`。修改 REST 契约先改 `gateway.api` 并运行 `goctl api validate --api app/gateway/cmd/api/gateway.api`；修改 RPC 契约先改对应 `.proto` 再重新生成 pb/client/server。不要再新增 `services/<name>/main.go`。

Gateway 的边缘配置在 `app/gateway/cmd/api/etc/gateway-api.yaml`：

- `JWTSecret` 留空时从 `CITYFLOW_JWT_SECRET` 读取，必须和所有后端进程使用同一密钥；本地缺省使用开发 secret 并打印告警。
- `AuthStatusCacheTTLSeconds` 默认 5 秒；缓存 active/inactive，不缓存 Identity 不可用错误。
- `RateLimitRPS`/`RateLimitBurst` 为进程级令牌桶；`/healthz`、`/readyz` 不参与限流。
- `RequestTimeoutSeconds` 默认 15 秒，只作用于 REST 路由；WSS 路由单独注册，不套短超时。
- `Timeout: 0` 关闭 HTTP server 级写超时，避免长连接被提前切断；REST 超时由路由级 `rest.WithTimeout` 控制。
- `Middlewares.Log: false`、`Middlewares.Recover: false`，统一使用 Gateway 自己的 AccessLog 和 Recover。
- `TrackingStreamURL` 默认 `http://127.0.0.1:8093`，只由 Gateway 反代 WSS；`UploadDir` 为空时依次看 `CITYFLOW_UPLOAD_DIR`、`uploads`。

## Docker 基础设施模式

启动全部依赖：

```powershell
docker compose -f deploy/docker-compose.yml up -d
```

Compose 启动 MySQL、MongoDB、Redis、PostGIS、RabbitMQ、Kafka；默认端口：MySQL `3307`、MongoDB `27018`、Redis `6380`、PostGIS `5434`、RabbitMQ `5673`、管理端 `15673`、Kafka `9093`。MongoDB 使用 `deploy/mongo-init.js` 在空数据卷首次启动时创建应用账号；`deploy/.env` 需要设置 `MONGO_ROOT_PASSWORD`、`MONGO_DISCOVERY_PASSWORD`、`MONGO_TRACKING_PASSWORD`（示例见 `deploy/.env.example`）。PostGIS 只供 `mapimport` 读取桂林 OSM 数据，Discovery 运行时不连接 PostGIS。

> 如果宿主机已有 MySQL 占用 `3307`，Docker 的 MySQL 端口映射无法生效。此时服务实际连接的是宿主机 MySQL；`init-service-databases.ps1` 直接连 `127.0.0.1:3307` 建库建账号，因此两条路径都能工作。可用 `CITYFLOW_DB_HOST`、`CITYFLOW_DB_PORT`、`CITYFLOW_DB_ROOT_USER`、`CITYFLOW_DB_ROOT_PASSWORD` 覆盖初始化目标。

启动完整微服务（依赖已拉起时）：

```powershell
.\scripts\microservices\start-local.ps1 -Build -SkipDocker
```

各服务配置在各自 `etc/*.yaml`，Gateway 通过 `gateway-api.yaml` 指向七个 gRPC endpoints 和 Tracking WSS。`REDIS_ADDR`、`CITYFLOW_JWT_SECRET`、`RABBITMQ_URL` 等共享环境变量按需覆盖。

五个有 MySQL 的服务（Identity、Task、Discovery、Payment、Promotion）各自读取专用 DSN；Reaction 和 Tracking 不使用 MySQL DSN；站内收件箱共用 `TASK_DATABASE_DSN`。Discovery 和 Tracking 各自连接自己的 MongoDB 逻辑库：

```dotenv
IDENTITY_DATABASE_DSN=identity_dev:identity_dev_pw_2026@tcp(127.0.0.1:3307)/cityflow_identity?parseTime=true&charset=utf8mb4&loc=UTC
TASK_DATABASE_DSN=task_dev:task_dev_pw_2026@tcp(127.0.0.1:3307)/cityflow_task?parseTime=true&charset=utf8mb4&loc=UTC
DISCOVERY_DATABASE_DSN=discovery_dev:discovery_dev_pw_2026@tcp(127.0.0.1:3307)/cityflow_discovery?parseTime=true&charset=utf8mb4&loc=UTC
PAYMENT_DATABASE_DSN=payment_dev:payment_dev_pw_2026@tcp(127.0.0.1:3307)/cityflow_payment?parseTime=true&charset=utf8mb4&loc=UTC
PROMOTION_DATABASE_DSN=promotion_dev:promotion_dev_pw_2026@tcp(127.0.0.1:3307)/cityflow_promotion?parseTime=true&charset=utf8mb4&loc=UTC
DISCOVERY_MONGO_URI=mongodb://discovery_app:cityflow_discovery_dev@127.0.0.1:27018/?authSource=cityflow_discovery
DISCOVERY_MONGO_DATABASE=cityflow_discovery
TRACKING_MONGO_URI=mongodb://tracking_app:cityflow_tracking_dev@127.0.0.1:27018/?authSource=cityflow_tracking
TRACKING_MONGO_DATABASE=cityflow_tracking
```

`start-local.ps1` 会先执行 `scripts/db/init-service-databases.ps1` 创建五个持久化服务 MySQL 库和账号，再启动服务；Reaction 只依赖 Redis/MQ，不建 MySQL 库。Discovery MongoDB 集合与 Tracking 轨迹集合由服务启动时的 `EnsureSchema` 幂等创建（创建集合、`$jsonSchema` 校验器和索引），不通过 SQL 迁移。MongoDB 应用账号需要自己库的 `readWrite` + `dbAdmin`；缺少 `dbAdmin` 时 `collMod` 和商家投影重建的 `renameCollection` 会报 Unauthorized。每个服务只应用自己的 `service/<service>*.sql`；不再复制旧 `cityflow` 数据，也没有兼容视图。`CITYFLOW_SEED_DEMO=false` 可关闭 Identity 的演示账号初始化。

MongoDB 初始数据需要手动导入一次（空库不会自动灌数据）：

```powershell
# 把 PostGIS 导入源里的桂林 OSM 图层写入 cityflow_discovery
go run ./app/discovery/cmd/mapimport
# 从 MySQL 商家表重建 merchant_geo 投影（首次部署或投影损坏时）
go run ./app/discovery/cmd/merchantgeorebuild
```

两个工具默认从根目录 `.env` 读取配置：`mapimport` 另读 `configs/map.local.json` 的 `postgis_dsn`（或 `MAP_POSTGIS_DSN`/`-postgis-dsn`），`merchantgeorebuild` 读取 `DISCOVERY_DATABASE_DSN` 和 `DISCOVERY_MONGO_URI`。`mapimport` 按批次 `source_version` 覆盖写入并清理旧批次；`merchantgeorebuild` 写临时集合 `merchant_geo_rebuild` 后原子重命名替换 `merchant_geo`。本地 2026-12-18 实测结果是 2,036 POI、40,094 道路、18 行政区，重建 1 家演示商家。

Redis 通过 `REDIS_ADDR` 可选启用：Identity 用于刷新会话，Tracking 用于位置快照/GEO/待归档轨迹，Reaction 用于点赞状态/计数/投影队列，Gateway/Task 用于账号状态缓存；不设置或 Redis 暂时不可用时，鉴权直接读取 MySQL。缓存默认 5 秒过期，可用 `AUTH_STATUS_CACHE_TTL_SECONDS` 调整。Reaction 是独立进程，启动端口 `8097`，只依赖 Redis 与 RabbitMQ。

MQ（RabbitMQ 或 Kafka，由 `CITYFLOW_MQ_URL` 选择）用于跨服务事件：Task outbox relay 发布 `task.created.v1`/`task.completed.v1`/`task.cancelled.v1`，Task 的 `task.inbox` 消费者把它们投影成站内信；Payment 发布支付结果；Discovery 商家 outbox 发布 `merchant.changed.v1`，自己的 `discovery.merchant-geo` 消费者投影到 MongoDB `merchant_geo`；Tracking 归档器发布 `rider.track.batch.v1` 到 `tracking.track-archive`，消费者写 MongoDB 后删除 Redis 成员。`MQ_URL`/`CITYFLOW_MQ_URL` 为空时事件链路停用，RPC 主链路仍可工作；Tracking 的 MQ URL 使用 `RABBITMQ_URL`（若设置了 `CITYFLOW_MQ_URL` 则以它为准）。RabbitMQ 下先跑 `go run ./tools/mqtopology`（`start-local.ps1` 已包含）预建 exchange、队列和绑定；Kafka 下这是空操作，事件类型即 topic、队列名即消费组。

Gateway 的 WSS 路由是 `GET /api/v1/tasks/{id}/location/stream`，浏览器握手时在 `Sec-WebSocket-Protocol` 中发送 `cityflow` 和 `bearer.<JWT>`。Gateway 只把请求重写为 `/internal/tasks/...` 后反代到 Tracking `8093`；Tracking 本地验签、通过 Identity 校验账号 active，并调用 Task `CanTrack` 校验任务归属后订阅骑手。不要绕过 Gateway 直接连 `8093` 验收。

骑手位置 REST 路由也由 Gateway 暴露：`POST /api/v1/riders/me/location` 每 10 秒最多一次，`task_id` 仅作实时标注；`GET /api/v1/tasks/{id}/location` 快照、`GET /api/v1/tasks/{id}/history?after=&limit=` 历史、`GET /api/v1/platform/rider-locations` 管理员附近。Tracking 在 Redis 中保存快照、GEO 和按骑手追加的待归档 ZSET，归档器经 MQ 批量写入 MongoDB `cityflow_tracking.rider_track_points`，消费者确认写入成功后才删除 Redis 成员；历史从 Task 的 `task_events` 时间窗合并查询 MongoDB 归档和 Redis 待归档点，任务结束后仍可查询。Redis 不可用时内存模式重启即清空；没有 MongoDB 或 MQ 时只保留 Redis 待归档数据，不启用异步归档。

商家账号登录 `/merchant` 可自行新增、编辑和归档门店。地图点击选点或搜索地点后保存，对外地图只显示营业中的门店；暂停/关闭/归档会隐藏。高德 POI 搜索结果只用于选位置，不会自动成为平台商家。

商家联调脚本 `node scripts/merchant-map-smoke.cjs` 使用 `CITYFLOW_TEST_URL` 指向独立的可丢弃演示服务。MySQL 归档重建测试可通过 `CITYFLOW_TEST_MYSQL_DSN` 指定专用测试库执行。

数据库连接池可通过 `DATABASE_MAX_OPEN_CONNS`、`DATABASE_MAX_IDLE_CONNS`、`DATABASE_CONN_MAX_IDLE_SECONDS` 和 `DATABASE_CONN_MAX_LIFETIME_SECONDS` 调整；REST 超时、限流和 WSS 路由在 `gateway-api.yaml` 配置。默认值见 [`configs/local.env.example`](../../configs/local.env.example)。

`/livez` 只检查进程是否存活，`/readyz` 会检查数据库是否可用（Discovery 同时检查 MySQL 与 MongoDB，Tracking 检查 Redis/MongoDB 等已装配依赖）。多个 API 实例可以共享同一个 MySQL、MongoDB、Redis 和 JWT 密钥，但当前 Compose 只启动单节点 MySQL、MongoDB、Redis、PostGIS、RabbitMQ、Kafka，尚未提供主备切换或多可用区容灾。内存模式仅适用于单实例开发与测试。

## 演示账号

密码统一为 `cityflow123`：

| 角色 | 邮箱 |
|---|---|
| 用户 | `user@cityflow.local` |
| 商家 | `merchant@cityflow.local` |
| 骑手 | `rider@cityflow.local` |
| 管理员 | `admin@cityflow.local` |

## 检查

```powershell
go test ./...
go test -race ./...
go vet ./...
go build ./...
docker compose -f deploy/docker-compose.yml config --quiet
```

Docker 容器未启动时仍可运行内存模式测试；真实 MySQL 连接需要可访问的 MySQL 实例。

Reaction 的 Redis 生命周期测试默认跳过；需要真实 Redis 时指定地址，测试会使用 DB 15 并在结束后清空该测试库：

```powershell
$env:CITYFLOW_TEST_REDIS_ADDR='127.0.0.1:6380'
go test -count=1 ./app/reaction/internal/adapter/redis
```

## 日常改动顺序

1. 先更新对应的产品、架构或 API 文档。
2. 在对应服务的 `domain` / `application` / `internal/adapter` / `cmd` 文件中实现；共享能力才放 `internal/platform`。
3. 为权限、状态流转和并发行为补充必要测试。
4. 运行检查后再合并到下一阶段。

