## 项目概述

npm-auto-proxy 是一个面向 npm registry 的高并发 HTTP 路径转发代理（Go 1.26）。对每个请求**并发竞速 HEAD 探测**多个上游，再从**最高优先级的健康上游**下载，下载失败自动回退到下一个。每个上游可单独配置固定 IP 解析与 HTTP/SOCKS5 代理。可选开启**包元数据 tarball URL 重写**，把上游返回的 `dist.tarball` 绝对 URL 改写为指向本代理，便于下游经本代理下载 tarball。

## 常用命令

构建 / 运行：
- `./build.sh v1.0.0` — 构建二进制并通过 ldflags 注入 `main.version`
- `go build` — 普通构建
- `./npm-auto-proxy start` — 启动（不带子命令时默认即 `start`）
- `DEBUG=1 ./npm-auto-proxy start` — 开启 per-request debug 日志
- `./npm-auto-proxy check` — 逐个探测上游连通性（全部成功 exit 0，否则 exit 1）

质量：
- `go vet ./...` — 静态检查
- `go test ./...` — 全量测试
- `go test ./internal/proxy/ -run TestRaceSkipsUnhealthy` — 运行单个测试
- `go test -race ./...` — 竞速检测（HEAD race 的并发测试在 `router_race_test.go`，改动竞速逻辑时务必带 `-race`）

环境变量：
- `CONFIG_PATH` — 配置文件路径（默认 `config.yaml`）
- `DEBUG` — 任意非空值开启 debug 日志
- `REMOTE_CONFIG_URL` — `download-config` 子命令下载配置的目标 URL
- 启动时自动读取可选的 `.env`，已有环境变量不被覆盖（见 `main.go:loadEnv`）

## 架构

`main.go` 按子命令分发：加载 config → 构建 `proxy.Router` → 交给 `httpserver.Server`。核心逻辑集中在 `internal/proxy`。

### 请求的两阶段策略（最重要的"大局"）

`Router.ServeHTTP` 做最长前缀路由匹配，命中后交给 `compiledRoute.serve`，后者按方法分三条路径：

1. **非 GET**：请求 body 只能被消费一次，**既无法 race 也无法回退**，直接经 `Relay` 转发给最高优先级候选并原样透传状态码/响应体（仅传输错误回 502）。
2. **单候选 GET**：直接 `Forward(..., relayErrors=true)`，单次请求内完成流式缓存/元数据重写或原样透传 `>=400` 错误，仅传输错误回 502。
3. **多候选 GET**：先 `raceHead` 并发 HEAD 探测所有候选 → 得到健康上游 → 按 priority 升序逐个下载，某上游 `Forward` 失败则回退下一个；全部确定 4xx/5xx 时经最高优先级候选 `Relay` 透传，全部传输错误回 502。

改动请求流程时必须同时兼顾 GET 的回退链与非 GET 的"一锤定音"差异。

### HEAD race 三段式（`raceHead` / `raceHeadOnce`）

- 并发对所有候选发 HEAD，先等 `strategy.head.firstTimeout` 内的**首个**成功；
- 首个成功后把等待重置为 `strategy.head.grace`，给其余上游一个宽限期；
- 若整轮存在超时/网络错误/5xx 导致无健康上游，按 `strategy.head.retries` 重跑整轮（总尝试 = retries+1）；全员确定 4xx 或请求已取消时立即结束不重试；
- status 在 `[200, 400)` 视为健康。

### `Upstream.Forward` 的返回约定（fallback 的基石）

`Forward` 返回 `(committed bool, complete bool, status int)`：
- `committed=true, complete=true, status<400`：完整成功响应**已写入** w，可安全提交磁盘缓存。
- `committed=true, complete=false`：响应已提交但流中途中断、已透传单候选错误或元数据重写响应，不可回退且**不得提交磁盘缓存**。
- `committed=false, status==0`：连接/协议错误，**零写入**，调用方应回退下一个上游。
- `committed=false, status>=400`（仅 `relayErrors=false`）：上游给了**确定的 HTTP 应答**（如 404），**零写入**且有界排空保活连接，调用方可继续回退，全部确定应答时再透传该 status。

"committed=false ⟹ 零写入"这一不变式必须保持，否则回退链会写出脏响应。

### 确定应答透传（`Upstream.Relay`，避免 404→502）

- 非 GET 直接经 `Relay` 发往最高优先级候选并原样透传（含 `401`/`404`/`409` 等），无须重发 body。
- 单候选 GET 经 `Forward(..., relayErrors=true)` 在单次请求内直接透传 `>=400`。
- 多候选 GET 所有候选均未提交 2xx/3xx、但至少一个给出确定 status（≥400）时，`serve` 用最高优先级候选的 `Relay` 原样透传。只有全部传输错误（status 全为 0）时才合成 502。

### 包元数据 tarball URL 重写（rewrite，`internal/proxy/metadata.go`）

开启 `rewrite.enabled` 后，`Forward` 在响应已确定提交（status < 400）之后，对**包元数据**请求（`GET` 且路径不含 `/-/`，见 `isPackageMetadataPath`）做特殊处理：缓冲响应体（上限 `maxMetadataBytes` = 64 MB；超限时完整流式透传绝不截断），使用 `json.RawMessage` 仅解析 `versions.*.dist` 与顶层 `dist`，把 `dist.tarball` 的 `scheme://host`（含 `externalUrl` 可选子路径前缀）替换为本代理地址后输出。tarball 下载与其他响应仍走原始流式透传，不受影响。

**gzip 处理**：下游（Verdaccio/npm）会带 `Accept-Encoding: gzip`，若原样转发，上游返回的 gzip 元数据无法被 `json.Unmarshal` 解析、tarball 不会被重写（直接透传未重写的上游字节）。故元数据 GET 在**出站前剥离 `Accept-Encoding`**，由 Go transport 自行加 gzip 并透明解压，保证 `resp.Body` 恒为明文 JSON。仅对元数据路径生效，tarball 下载仍保留客户端的编码。

重写目标 base **按每个请求**动态确定（`rewriteBaseURL`），优先级：配置 `rewrite.externalUrl` > `X-Forwarded-Proto`（仅 `http`/`https`）+ `X-Forwarded-Host` > 请求自身 `Host`；转发头取逗号链最左（原始客户端）值，动态推导时附加 `Vary: Host, X-Forwarded-Host, X-Forwarded-Proto`。重写后 body 长度可能变化，故删 `Content-Length` 并强制 `Content-Type: application/json`。**保留**上游 `ETag`/`Last-Modified` 并透传 304。读 body 失败仍返回 false（零写入）以保留回退。
### tarball 磁盘缓存（cache，`internal/cache/`）

可选功能，配置 `cache.directories`（数组，每项 `{path, type}`，`type` ∈ `read`（默认）/`write`，**最多一个 `write`**）即开启。**仅缓存压缩包**——`isCachablePath` 判定路径以 `.tgz`/`.tar.gz`/`.zip`/`.gz`/... 结尾；包元数据路径无此后缀，且 `teeResponseWriter` 额外拒绝对非 `200 OK`（如 `206`）、带 `Content-Encoding` 或 JSON `Content-Type` 的响应落盘。缓存**永久**（无 TTL / 无淘汰 / 无容量上限）。缓存键即规范化后的**请求路径**（`cacheRelPath`：拒绝 `\`/`\x00`/`..`/`.tmp` 首段并经 `path.Clean` 归一化，且通过 `joinUnderRoot` 兜底根路径安全；带查询串时追加短哈希避免碰撞）。

`Router` 持有 `*cache.Cache`（`NewRouter` 从 `cfg.CacheReadDirs()`/`cfg.CacheWriteDir()` 构建，无缓存配置时为 nil；注意只读命令 `check` 直接构造 `Upstream`，绝不初始化 `Cache` 以免误删运行中服务的 `.tmp/`）。`compiledRoute.serve` 里三处接入（均在 GET 且命中可缓存路径时）：

1. **读命中（`OpenHit` + `Hit.Serve`）**：在竞速 / 加锁之前先查所有读目录（含 write 目录）。命中即直接流式回客户端（`Content-Type: application/octet-stream`、`Content-Length`、`X-Cache: HIT`），**完全绕过** HEAD 竞速与上游下载。
2. **按路径加锁去重（`Acquire`）**：仅在存在 `writeDir` 时生效（纯只读缓存不加锁）。`Acquire` 使用每键引用计数 + 1-容量信号量 channel 支持 `ctx.Done()` 取消退出；持锁内若二次 `OpenHit` 命中则**立即释放锁再流式发包**，保证并发 follower 并行读盘不被慢客户端阻塞；未命中则由 leader 持锁至落盘完成。
3. **写入（`Capture` + `teeResponseWriter`）**：`captureWriter` 把 `w` 包成 tee，下载字节边流给客户端边 tee 到 `<writeDir>/.tmp/cap-*` 临时文件。仅在 `Forward` 流完整结束（`complete=true`）、状态码 `200`、无 `Content-Encoding`、非 JSON、未截断且 `Close()` 成功时，`finalize(true)` 用 `os.MkdirAll` + `os.Rename` 原子落盘；失败时关闭句柄并删除临时文件。`New` 时清理上次崩溃残留的 `.tmp` 临时文件。

### 优先级语义

`priority` **数值越小越优先**。`sortByPriority` 做升序稳定排序，下载顺序与健康列表排序都依赖它。

### 每上游独立运行时（`internal/proxy/upstream.go`）

每个上游有独立的 `http.Transport`（连接池，默认 `ResponseHeaderTimeout: 30s`）和两个 client：`headClient`（不跟随重定向）与 `forwardClient`（跟随重定向，带下载超时）。`proxy` 与 `resolve` 互斥生效（启用 `proxy` 时优先走 `http`/`https`/`socks5`/`socks5h` 且 SOCKS5 复用带 10s 超时的 dialer；未启用 `proxy` 时 `resolve` 仅对上游目标 host 固定 IP 拨号，跨域 302 重定向走正常 DNS）。

### 配置加载（`internal/config/config.go`）

`Load` 顺序：填默认值 → YAML 解析 → `normalizeRoutes`（候选来源优先级：`upstreams` > `upstream` > 全部上游）→ `validate` → 按最长前缀稳定排序路由（保证 `/` 兜底不淹没具体路由）。所有时长字段经 `parseDurationDefault`，空串回落到默认值。

### 日志分层

- `Upstream` 层（download 失败、HEAD 整轮重试等）用 `log.Printf` **无条件**输出，属运维必需的错误日志，生产环境也保留。
- per-request 的路由匹配 / HEAD 竞速 / 回退细节由 `Router.debug`（`DEBUG` 环境变量）控制，经 `(*Router).debugf` 输出带 `[debug]` 前缀的行，关闭时为零开销空函数。

约定：新增请求级诊断信息走 `debugf`（仅 debug 时可见），新增真实错误走 `log.Printf`（始终可见）。
