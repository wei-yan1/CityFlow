# CityFlow HTTP 压测工具

放这里是本地工具，二进制在 `bin/`，已被项目 `.gitignore` 的 `*.exe` 规则忽略。下面的命令默认在 `tools/loadtest` 目录执行。

## 已安装

| 工具 | 版本 | 用途 | 启动方式 |
|---|---|---|---|
| `k6` | v2.4.0 | 脚本化场景、固定 QPS、阈值和 p95/p99 | `.\bin\k6.exe` |
| `hey` | v0.1.5 | 临时发压、快速看 requests/sec | `.\bin\hey.exe` |
| `vegeta` | v12.13.0 | 恒定 RPS、延迟分布和结果归档 | `.\bin\vegeta.exe` |

`wrk` 不原生支持 Windows，也没有在这里安装；需要它时用 WSL。

## 0. 一键三层压测（推荐）

脚本自己起一个独立的 `18088` 高限流 Gateway，跑完自动停；不动 `8087` 的正式配置，也不动已经在跑的 `8088`。如果检测到 `8090/8091/8092/8093/8094/8095/8097/8098` 有端口没监听，会自动调用 `start-stack.ps1`：先拉起 Docker Desktop 和新项目的 MySQL、Redis、RabbitMQ，再启动 7 个 gRPC 服务（站内收件箱已在 Task 内，不再有 `8099`）。

`start-stack.ps1` 只负责新项目这一套，不会启动旧 Gin 的 `:8089`，不会启动旧库 `cityflow`，也不会启动旧项目的进程或端口。新项目仍用自己的 `cityflow_dev` 库。

```powershell
cd C:\Users\MR\Desktop\CityFlow\tools\loadtest
# 推荐 PowerShell 7；没有 pwsh 时用 powershell（脚本已带 UTF-8 BOM，5.1 也能正确解析中文）
pwsh -ExecutionPolicy Bypass -File .\run-qps.ps1
```

也可以直接双击 `run-qps.cmd`；跑完窗口会停住，方便截图。想单独先把服务拉起来，可以只跑：

```powershell
powershell -ExecutionPolicy Bypass -File .\start-stack.ps1
```

> `run-qps.ps1` 和 `start-stack.ps1` 必须保存为 **UTF-8 with BOM**。Windows PowerShell 5.1 会把无 BOM 的 UTF-8 当成 ANSI，中文字符串里的续字节可能被误判成 `}`、引号等语法符号。

也可以直接双击 `run-qps.cmd`；跑完窗口会停住，方便截图。

默认本机增强档：10 秒、150 并发、只读业务链 75 VUs；Gateway 单独发 100 万请求（按 100k/s 目标设置），接口场景顺序执行，整轮约数分钟。先快速验证可以缩短：

```powershell
powershell -ExecutionPolicy Bypass -File .\run-qps.ps1 -DurationSeconds 5 -Concurrency 50 -BusinessVUs 10 -SkipBusiness
```

结果写到 `docs\qa\perf\qps-<时间戳>\`：

| 文件 | 内容 |
|---|---|
| `summary.md` | 可直接截图的三层结果表 |
| `results.csv` | Gateway / 核心接口逐场景 QPS、P95/P99、响应字节、CPU |
| `business.csv` | 只读业务链吞吐、HTTP 请求速率、检查通过率 |
| `business-summary.json` | k6 原始汇总 |
| `raw\` | 每个场景的 `hey` 原始输出 |
| `console.txt` | 本次终端记录 |

三层口径：

- **Gateway QPS**：`GET /healthz`，请求数按测试时长 × 100k 设置（默认 100 万），只测接入层本地处理，不经过 gRPC/MySQL/Redis。
- **核心接口 QPS**：任务列表、任务详情、任务骑手、支付、骑手资料、商家资料、通知未读、结算、优惠券；单接口极限。
- **只读业务链吞吐**：k6 固定 5 步查询链路（列表 → 详情 → 骑手 → 支付摘要 → 通知未读），五步成功一轮计 1 次成功链路；用于体现多个服务串联读取能力，不包含下单或真实支付写入。

`18088` 的限流是 30000 RPS / burst 60000，`8087` 默认只有 100 RPS / burst 200，所以不要拿 `8087` 测容量。

截图：保持 PowerShell 窗口，按 `Win+Shift+S` 框选 `summary.md` 对应的终端结果表；不要截 `.env`、token 文件或带 `Authorization` 的终端历史。脚本不会把 token 写入 CSV、summary 或 `console.txt`。

## 0.5 一键写链路压测（run-write）

`run-write.cmd` / `run-write.ps1` 测六条写链路 + 两个正确性场景，复用与 run-qps 相同的 18088 独立网关和自动拉栈逻辑：

| 场景 | 1 TPS 的定义 | 关键参数 |
|---|---|---|
| payment | 创建报价任务 → 创建支付单 → mock 支付 PAID 落盘（3 写 + 1 次幂等重放校验） | `-PayVUs`（默认 50） |
| lifecycle | 创建 → 支付 → 抢单 → ARRIVED → PROCESSING → COMPLETED（8 写，完成事件与 outbox 同事务） | `-LifeVUs`（默认 20，上限 20） |
| race | 正确性：N 张已支付任务并发抢，每张恰好被抢到一次，其余 409 | `-RaceTasks`（默认 20）/ `-RaceAttempts`（默认 200） |
| likes | 商家点赞（MySQL 月度事实表）与通用表态（Reaction Redis）分开计数 | `-LikeVUs`（默认 30） |
| location | 骑手位置上报；首报按10秒窗口错峰，服务端10s/骑手限频，容量 = 骑手数/10s；单探针验证429 | `-LocRiders`（默认 100） |
| coupon | 领券吞吐（每次带幂等键 + 同键重放校验）；吞吐完全结束后再跑限量券并发抢领，成功数必须恰好等于库存 | `-ClaimVUs`（默认 40）/ `-RaceCouponStock`（默认 30）/ `-RaceCouponAttempts`（默认 200） |
| couponpay | 带券支付闭环：USER 账号领券 → 10 元任务 → 带券支付单（折扣 1 元/实付 9 元）→ mock 支付 → 券变 USED；另跑取消退款，验证券回 UNUSED | `-CouponPayVUs`（默认 30）/ `-ReleaseVUs`（默认 4） |

每个场景的 k6 阈值都是 `http_req_failed<0.001` 且 `checks>0.999`（对应 0.1% 错误率目标）。

```powershell
pwsh -ExecutionPolicy Bypass -File .\run-write.ps1 -DurationSeconds 10
# 只跑部分场景：
pwsh -ExecutionPolicy Bypass -File .\run-write.ps1 -Scenarios payment,lifecycle -PayVUs 40
# 只跑优惠券两条：
pwsh -ExecutionPolicy Bypass -File .\run-write.ps1 -Scenarios coupon,couponpay -ClaimVUs 60 -CouponPayVUs 40
```

前提：Payment 需开启 `CITYFLOW_PAYMENT_ALLOW_MOCK_PAY=true`（runner 自动拉栈时会设置；`start-local.ps1` 也会设置）。若 payment 是未开启的旧进程，预检会报 403 并提示重启方式。

优惠券前提：项目没有创建券的 HTTP/RPC 接口，runner 用 SQL 直插两张 LOADTEST 专用券（从 `.env` 的 `PROMOTION_DATABASE_DSN` 解析连接，走 `docker exec cityflow-mysql`），每轮重置库存并清掉 Redis 库存闸门 `prs:coupon:<id>`。演示券（WELCOME5 / RIDE20 / CAMPUS3）不受影响。

数据隔离：`lt-*` 专用账号（固定邮箱跨次复用）、`LOADTEST` 标题任务、`lt-pr-*` 合成表态目标；演示账号不受影响。账号数会按支付/带券并发自动补足；领券吞吐和限量抢领使用独立账号池。大账号池 JWT 暂存在系统临时目录供 k6 读取，脚本退出时删除；不写入结果目录、日志或命令行。清理只取消本轮时间戳对应的未完成任务，不触碰历史压测轮次；已完成任务与结算保留为历史。结果写到 `docs\qa\perf\write-<时间戳>\`（summary.md 含正确性断言表）。

### 0.6 阶梯加压找上限（run-sweep）

`run-sweep.ps1` 按倍率逐级调用 `run-write.ps1`，每档重启独立 Gateway，找出「意外错误率 ≤ 0.1% 且业务正确性断言全部通过」的最大档位。默认基线是已验证的本机通过档：支付50 VU、点赞30 VU、骑手100、领券40 VU、带券支付30 VU；每档10秒。

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\run-sweep.ps1 -Levels "1,2,3" # 1x / 2x / 3x
powershell -NoProfile -ExecutionPolicy Bypass -File .\run-sweep.ps1 -Levels "1,1.5,2,2.5,3" # 自定义倍率
pwsh -ExecutionPolicy Bypass -File .\run-sweep.ps1 -MaxErrorRate 0.001 -DurationSeconds 60
powershell -NoProfile -ExecutionPolicy Bypass -File .\run-sweep.ps1 -Levels 5 -DurationSeconds 10 # 直接跑 5x
```

放大方式是加并发（`-PayVUs` / `-LikeVUs` / `-ClaimVUs` / `-CouponPayVUs`）和加骑手（`-LocRiders`）；`-LifeVUs` 固定 20（骑手 `max_concurrent_tasks` 硬上限）；抢券库存不放大，否则「成功数=库存」的断言会因账号不够而失败。任一档位越线即停止，上一档位即本机通过档位。k6 阈值失败会保留该档结果并继续汇总，不会中断后续写场景；sweep 再根据错误率和检查通过率停止加压。结论写到 `docs\qa\perf\sweep-<时间戳>\sweep-summary.md`。


## 先确认服务

```powershell
curl.exe http://127.0.0.1:8087/readyz
```

压测机和被压服务尽量分开。本机上同时跑 Gateway、八个 gRPC 服务和压测进程，QPS 结果会被 CPU、端口和客户端本身限制，不能直接当作服务上限。

## 1. k6：固定到达速率

`hot.js` 默认打公开热店榜接口。`RATE` 是目标 QPS，`DURATION` 是持续时间：

```powershell
.\bin\k6.exe run .\hot.js `
  -e BASE_URL=http://127.0.0.1:8087 `
  -e CATEGORY=FOOD `
  -e RATE=50 `
  -e DURATION=30s
```

历史月加 `MONTH=202610`。结果里的 `http_reqs` 是实际完成请求速率，`http_req_duration` 看 p95/p99，`http_req_failed` 看错误率。

如果只想快速跑一次：

```powershell
.\bin\k6.exe run .\hot.js -e RATE=100 -e DURATION=15s
```

## 2. hey：临时快速发压

```powershell
.\bin\hey.exe -n 10000 -c 50 "http://127.0.0.1:8087/api/v1/merchants/hot?category=FOOD&limit=20"
```

`-n` 是总请求数，`-c` 是并发数。输出重点看 `Requests/sec`、`Average`、`P95`、`P99` 和非 2xx 数量。

## 3. vegeta：恒定 RPS

先建目标文件：

```powershell
@'
GET http://127.0.0.1:8087/api/v1/merchants/hot?category=FOOD&limit=20
'@ | Set-Content -Encoding utf8 .\targets-hot.txt
```

100 RPS 持续 30 秒：

```powershell
.\bin\vegeta.exe attack -duration=30s -rate=100 -targets .\targets-hot.txt -output .\hot.bin
.\bin\vegeta.exe report .\hot.bin
```

`vegeta` 的原始结果是二进制，不要用 PowerShell 管道直接接 `report`，否则可能被编码成文本导致报告失败。

需要保存原始结果时，上面的 `-output` 已经是保存方式；也可以把 `hot.bin` 留给后续 `report`、`plot` 使用。

## 口径

- 先做 1 分钟空载基线，再逐级加 QPS；每一级至少跑 30 秒，记录 `实际 QPS`、`p95`、`p99`、`错误率`、`Gateway/服务 CPU`。
- 出现 `http_req_failed` 上升或 p99 明显抬头时，那一级就是拐点，不要只报一个最高 QPS。
- 公开热榜接口不带登录态；如果要压点赞或商家接口，需要单独处理 JWT，且写接口会改数据，不要拿生产账号直接打。
