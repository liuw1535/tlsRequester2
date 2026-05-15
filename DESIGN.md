# 高性能 uTLS TLS 请求器设计方案

## 目标

本项目目标是实现一个基于 Go 和 `uTLS` 的高性能 TLS 请求器，编译后可被 Python、Node.js、Java、Rust、PHP、C# 等语言调用。核心能力包括：

- 模拟主流浏览器 TLS ClientHello 指纹。
- 支持 HTTP/1.1、HTTP/2，预留 HTTP/3 扩展空间。
- 支持请求 body 为二进制数据。
- 支持响应体流式读取，避免大响应一次性载入内存。
- 支持连接复用、代理、超时、取消、重试和高并发。
- 提供稳定的跨语言调用接口。

## 总体架构

推荐采用“核心 Go 引擎 + 多种对外通信适配层”的结构：

```text
┌─────────────────────────────────────────────────────────────┐
│                     外部语言调用方                           │
│ Python / Node.js / Java / Rust / PHP / C# / CLI              │
└───────────────┬─────────────────────┬───────────────────────┘
                │                     │
        本地 RPC / HTTP API      C ABI / 动态库
                │                     │
┌───────────────▼─────────────────────▼───────────────────────┐
│                     API Adapter Layer                         │
│ REST / Unix Socket / Named Pipe / gRPC / C Shared Library      │
└───────────────────────────┬─────────────────────────────────┘
                            │
┌───────────────────────────▼─────────────────────────────────┐
│                     Request Engine                            │
│ 请求调度 / 连接池 / 代理池 / 超时控制 / 取消 / 指标统计          │
└───────────────────────────┬─────────────────────────────────┘
                            │
┌───────────────────────────▼─────────────────────────────────┐
│                  Transport Layer                              │
│ uTLS ClientHello / HTTP1 / HTTP2 / DNS / Proxy / ALPN          │
└───────────────────────────┬─────────────────────────────────┘
                            │
┌───────────────────────────▼─────────────────────────────────┐
│                     Remote Server                             │
└─────────────────────────────────────────────────────────────┘
```

核心请求逻辑应尽量保持为纯 Go package，对外通信层只做协议转换。这样后续无论要编译为命令行程序、后台服务、动态库，还是嵌入其他 Go 项目，都不会影响核心逻辑。

## 跨语言调用方式

建议同时支持两类接口：本地服务模式和动态库模式。

### 1. 本地服务模式

将请求器编译为一个常驻进程，例如 `tls-requester-server`。其他语言通过本地端口、Unix Domain Socket 或 Windows Named Pipe 调用。

推荐优先级：

1. Unix Domain Socket / Named Pipe
2. Loopback HTTP API
3. gRPC

优点：

- 跨语言最简单。
- 不需要处理不同语言 FFI 的内存所有权问题。
- 更容易支持流式响应。
- 连接池可以长期驻留，性能更稳定。
- 崩溃隔离更好，请求器异常不会直接带崩调用方进程。

缺点：

- 需要额外管理一个本地进程。
- 调用链比 FFI 多一次本地 IPC。

推荐在生产环境中优先使用本地服务模式。

### 2. 动态库模式

使用 Go `c-shared` 编译为 `.so`、`.dylib`、`.dll`，对外暴露 C ABI。

优点：

- 单进程集成。
- 部署时不需要额外启动服务。
- 对部分桌面软件、移动端或嵌入式环境更方便。

缺点：

- Go runtime 嵌入动态库后，内存、线程、信号处理更复杂。
- 流式响应需要回调函数或句柄式读取 API，设计难度更高。
- 不同语言的 FFI 封装成本较高。
- 长连接池和调用方生命周期绑定，隔离性较弱。

动态库模式适合对部署形态有强约束的场景，不建议作为唯一接口。

## 推荐通信协议

### HTTP 本地 API

本地服务模式可以先实现 HTTP API，简单、稳定、调试方便。

请求示例：

```http
POST /v1/request HTTP/1.1
Content-Type: application/json

{
  "method": "POST",
  "url": "https://example.com/upload",
  "headers": {
    "content-type": "application/octet-stream"
  },
  "body_encoding": "base64",
  "body": "AAECAwQ=",
  "tls_profile": "chrome_124",
  "proxy": "http://127.0.0.1:7890",
  "timeout_ms": 30000,
  "stream": false
}
```

普通响应：

```json
{
  "status": 200,
  "headers": {
    "content-type": ["application/json"]
  },
  "body_encoding": "base64",
  "body": "eyJvayI6dHJ1ZX0=",
  "tls": {
    "alpn": "h2",
    "profile": "chrome_124",
    "reused": true
  },
  "timings": {
    "dns_ms": 3,
    "connect_ms": 12,
    "tls_ms": 28,
    "ttfb_ms": 80,
    "total_ms": 120
  }
}
```

这种 JSON + base64 方式易用，但不适合大 body 或大响应。

### 流式响应协议

对于大响应和流式响应，建议使用双阶段接口：

1. `POST /v1/request/start` 创建请求任务。
2. `GET /v1/response/{request_id}/stream` 流式读取响应。

启动请求：

```json
{
  "method": "GET",
  "url": "https://example.com/large-file",
  "tls_profile": "chrome_124",
  "stream": true
}
```

返回：

```json
{
  "request_id": "req_01H...",
  "status_ready": true,
  "status": 200,
  "headers": {
    "content-type": ["application/octet-stream"]
  }
}
```

流式读取建议使用以下格式之一：

- HTTP chunked raw body：最简单，适合只需要响应体的场景。
- NDJSON frame：适合同时传输 header、body chunk、错误、统计信息。
- Server-Sent Events：调试方便，但对二进制不友好，需要 base64。
- WebSocket：双向能力强，但协议栈更复杂。

推荐使用 NDJSON frame：

```json
{"type":"headers","status":200,"headers":{"content-type":["application/octet-stream"]}}
{"type":"data","encoding":"base64","data":"AAECAwQ="}
{"type":"data","encoding":"base64","data":"BQYHCAk="}
{"type":"trailers","headers":{}}
{"type":"end","timings":{"total_ms":1200},"bytes_read":10485760}
```

NDJSON 的优势是跨语言解析简单，也能明确表达错误、取消和统计信息。缺点是二进制 chunk 需要 base64，会带来约 33% 体积膨胀。如果追求极限吞吐，可再增加二进制 frame 协议。

### 高性能二进制 IPC 协议

当 JSON 接口成为瓶颈时，可新增二进制协议。建议采用长度前缀 frame：

```text
| magic 4B | version 1B | type 1B | flags 2B | request_id 16B | length 4B | payload ... |
```

frame 类型：

- `0x01` request metadata
- `0x02` request body chunk
- `0x03` response headers
- `0x04` response body chunk
- `0x05` response trailers
- `0x06` error
- `0x07` cancel
- `0x08` end

metadata payload 可使用 Protobuf、MessagePack 或 CBOR。二进制 body chunk 原样传输，不需要 base64。这个协议更适合 SDK 内部使用，公开 API 仍可保留 HTTP JSON 版本。

## 请求 body 设计

请求 body 需要支持三种输入方式：

### 1. 小 body inline

适合 JSON API：

```json
{
  "body_encoding": "base64",
  "body": "AAECAwQ="
}
```

服务端解码后构造 `io.Reader`。

### 2. 大 body 分块上传

适合本地服务模式：

```text
POST /v1/request/{request_id}/body
Transfer-Encoding: chunked
Content-Type: application/octet-stream
```

请求器边读取调用方上传的数据，边转发到远端服务器，避免完整缓存。

### 3. 文件路径输入

适合超大文件上传：

```json
{
  "body_file": "/path/to/file.bin"
}
```

只有在调用方和请求器运行在同一机器且权限可控时才建议启用。需要限制可访问路径，避免本地文件读取风险。

## 响应 body 设计

响应体必须以 `io.Reader` 方式处理，避免 `io.ReadAll` 成为默认路径。底层语义应把响应 body 视为不透明字节流，而不是 JSON、文本或某种固定格式。

关键原则：

- HTTP status、headers 和 body 必须分离处理。
- 只要远端返回了合法 HTTP 响应，无论 status 是 `200`、`404` 还是 `500`，都应返回完整响应对象。
- 非 2xx 不应默认变成 SDK 异常并丢弃 body。
- `Content-Type` 只能作为上层解析提示，不能作为底层强制解析依据。
- JSON 解析、文本解码、文件保存都应由调用方或 SDK 的便捷方法完成，核心引擎只负责返回 bytes 或 stream。

推荐响应语义：

```text
有 HTTP 响应 = 返回 status + headers + body bytes/stream
无 HTTP 响应 = 返回 transport error
```

因此以下情况都必须能正常处理：

- `200` 返回图片、PDF、压缩包、protobuf 等二进制内容。
- `400` / `500` 返回 JSON 错误体。
- `404` 返回 HTML 或纯文本错误页。
- 任意状态码返回空 body。
- `Content-Type` 缺失或错误。

建议提供两类响应模式：

- buffered：小响应自动聚合，超过阈值返回错误或自动切换 stream。
- stream：响应 header 返回后，body 按 chunk 继续输出。

关键参数：

```json
{
  "stream": true,
  "max_buffer_bytes": 1048576,
  "read_chunk_bytes": 32768,
  "auto_decompress": false
}
```

默认建议：

- `stream=false` 时，`max_buffer_bytes` 默认为 4 MiB。
- `stream=true` 时，chunk 大小默认为 32 KiB 或 64 KiB。
- 默认不自动解压响应体，除非调用方明确设置。

buffered 模式下，即使响应是非 2xx，也应返回 base64 body：

```json
{
  "status": 500,
  "headers": {
    "content-type": ["application/json"]
  },
  "body_encoding": "base64",
  "body": "eyJlcnJvciI6InNlcnZlciBmYWlsZWQifQ=="
}
```

stream 模式下，即使响应是非 2xx，也应继续输出 body chunk：

```json
{"type":"headers","status":404,"headers":{"content-type":["text/plain"]}}
{"type":"data","encoding":"base64","data":"Tm90IGZvdW5k"}
{"type":"end","bytes_read":9}
```

只有 DNS、TCP、代理、TLS、HTTP/2 协议错误、超时、取消、响应流中途断开等传输层问题，才进入 `error` frame 或错误返回。

## 超时模型

超时不能只使用一个全局值。尤其是流式响应，如果用一个短 `total_timeout` 覆盖完整请求生命周期，正常的长连接、SSE、AI streaming、长轮询或大文件下载都会被误中断。

建议拆分为以下配置：

```json
{
  "connect_timeout_ms": 10000,
  "tls_timeout_ms": 10000,
  "response_header_timeout_ms": 30000,
  "stream_idle_timeout_ms": 60000,
  "total_timeout_ms": 0
}
```

语义：

- `connect_timeout_ms`：TCP 或代理连接超时。
- `tls_timeout_ms`：TLS 握手超时。
- `response_header_timeout_ms`：请求发出后等待响应 header 的超时。
- `stream_idle_timeout_ms`：流式响应期间，连续指定时间没有读取到任何 body 数据则中断。
- `total_timeout_ms`：整个请求最大耗时，包括读取响应 body。流式请求默认建议为 `0`，表示不启用总时长限制。

普通 buffered 请求可以启用 `total_timeout_ms`，覆盖完整生命周期。流式请求建议在 header 前使用连接、TLS 和 header 超时，header 后主要依赖 `stream_idle_timeout_ms`；是否启用总时长限制应由调用方显式决定。

Go 实现时不要在流式模式下直接使用 `http.Client{Timeout: ...}` 作为唯一超时控制，因为它会覆盖连接、重定向、等待 header 和读取 response body 的完整周期。更合适的做法是使用 request context、transport 级超时和带 idle deadline 的 response reader。

## TLS 指纹设计

TLS 指纹是该项目的核心。建议将 TLS 指纹抽象为 profile：

```json
{
  "tls_profile": "chrome_124",
  "http2_profile": "chrome",
  "header_order_profile": "chrome",
  "randomize_extension_order": false
}
```

### 预置 profile

建议内置：

- `chrome_120+`
- `chrome_android`
- `edge`
- `firefox`
- `safari`
- `ios_safari`
- `randomized`
- `custom`

Go 内部可映射到 uTLS 的 `ClientHelloID` 或自定义 `ClientHelloSpec`。

### 自定义 ClientHello

需要支持高级用户传入自定义 TLS 参数：

```json
{
  "tls_custom": {
    "min_version": "1.2",
    "max_version": "1.3",
    "cipher_suites": ["TLS_AES_128_GCM_SHA256"],
    "curves": ["X25519", "P256"],
    "alpn": ["h2", "http/1.1"],
    "signature_algorithms": ["ecdsa_secp256r1_sha256", "rsa_pss_rsae_sha256"]
  }
}
```

注意：真实浏览器指纹不只由 TLS ClientHello 决定，还包括：

- ALPN 顺序。
- HTTP/2 SETTINGS。
- HTTP/2 pseudo-header 顺序。
- Header 大小写、顺序和默认值。
- Accept-Encoding 行为。
- TCP 行为和代理出口特征。
- DNS 行为。

如果只模拟 TLS 而忽略 HTTP/2 SETTINGS 和 header order，仍然可能被识别。

## HTTP/2 指纹

浏览器模拟需要覆盖 HTTP/2 层：

- SETTINGS 参数和顺序。
- WINDOW_UPDATE 行为。
- PRIORITY 行为。
- pseudo-header 顺序，例如 `:method`、`:authority`、`:scheme`、`:path`。
- 普通 header 顺序。
- 是否启用 gzip、br、zstd。

Go 标准库 `net/http` 对 HTTP/2 的控制较有限。如果需要精确模拟浏览器 HTTP/2 指纹，建议使用可自定义 frame 和 settings 的 HTTP/2 transport，或者在 uTLS 连接之上自行接入 `x/net/http2` 并封装可控参数。

实现上可以分两档：

- 标准模式：使用 `net/http` + uTLS DialTLS，性能好、实现快。
- 指纹增强模式：自定义 HTTP/2 transport，控制 SETTINGS 和 header order。

## 连接池与并发模型

核心引擎应维护按目标维度隔离的连接池：

```text
pool key = scheme + host + port + proxy + tls_profile + http2_profile + sni + alpn
```

不能只按 host 复用连接，否则不同指纹、代理或 SNI 可能串用同一连接。

建议参数：

```json
{
  "max_idle_conns": 1024,
  "max_idle_conns_per_host": 64,
  "max_conns_per_host": 256,
  "idle_conn_timeout_ms": 90000,
  "disable_keepalive": false
}
```

并发模型：

- 每个请求一个 context，支持取消和分阶段超时。
- 请求 body 和响应 body 都通过流式 reader/writer 传输。
- 用 bounded worker / semaphore 控制全局最大并发。
- 对每个 host、proxy、profile 设置独立限流。
- 对慢客户端流式读取设置 backpressure，避免内存无限增长。

## 代理支持

建议支持：

- HTTP proxy
- HTTPS proxy
- SOCKS5
- SOCKS5h

代理配置：

```json
{
  "proxy": {
    "url": "socks5h://user:pass@127.0.0.1:1080",
    "connect_timeout_ms": 10000,
    "resolve": "proxy"
  }
}
```

DNS 策略：

- `local`：本地解析域名后连接代理。
- `proxy`：由代理解析域名，适合 SOCKS5h。
- `custom`：使用指定 DNS resolver。

对于浏览器指纹模拟，DNS 与代理出口也会影响整体识别结果。跨地区代理和 DNS 泄漏需要重点处理。

## 错误模型

对外错误应稳定结构化，不直接暴露 Go 原始错误字符串作为唯一依据。

```json
{
  "error": {
    "code": "tls_handshake_failed",
    "message": "TLS handshake failed",
    "detail": "remote error: tls: handshake failure",
    "retryable": false,
    "phase": "tls",
    "request_id": "req_01H..."
  }
}
```

建议错误码：

- `invalid_request`
- `dns_failed`
- `proxy_connect_failed`
- `tcp_connect_failed`
- `tls_handshake_failed`
- `http2_protocol_error`
- `request_body_failed`
- `response_body_failed`
- `stream_idle_timeout`
- `timeout`
- `canceled`
- `too_many_redirects`
- `buffer_limit_exceeded`
- `internal_error`

HTTP 非 2xx 状态码不是传输错误。只要服务端返回了合法 HTTP 响应，就应返回响应对象，并保留 status、headers 和 body。是否把非 2xx 映射成 SDK 层异常，应由 SDK 配置决定，且异常对象也必须保留原始响应体。

流式响应期间的错误建议用 frame 表示：

```json
{"type":"headers","status":200,"headers":{"content-type":["application/octet-stream"]}}
{"type":"data","encoding":"base64","data":"AAECAwQ="}
{"type":"error","code":"stream_idle_timeout","phase":"response_body","message":"stream idle timeout","bytes_read":4}
```

如果已经向调用方输出了部分 body，错误返回必须带上 `bytes_read` 和 `phase=response_body`，便于调用方判断是否可以重试或是否需要丢弃部分结果。

## 动态库 C ABI 设计

如果需要 `.so` / `.dll`，建议使用句柄式 API，而不是一次性传入所有参数。

示例：

```c
typedef void* TRClient;
typedef void* TRRequest;
typedef void* TRResponse;

TRClient tr_client_new(const char* config_json, char** err_json);
void tr_client_free(TRClient client);

TRRequest tr_request_new(const char* request_json, char** err_json);
int tr_request_write_body(TRRequest req, const uint8_t* data, size_t len, char** err_json);
int tr_request_close_body(TRRequest req, char** err_json);
void tr_request_free(TRRequest req);

TRResponse tr_client_do(TRClient client, TRRequest req, char** err_json);
int tr_response_status(TRResponse resp);
int tr_response_headers(TRResponse resp, char** headers_json, char** err_json);
int tr_response_read(TRResponse resp, uint8_t* buf, size_t buf_len, size_t* n, char** err_json);
void tr_response_free(TRResponse resp);

void tr_string_free(char* s);
```

关键点：

- 所有由 Go 分配并返回给外部语言的字符串，都必须提供 `tr_string_free`。
- 响应体通过 `tr_response_read` 分块读取。
- 请求体通过 `tr_request_write_body` 分块写入。
- 不要让外部语言直接持有 Go 指针内部结构。
- API 必须允许调用方取消请求，例如 `tr_request_cancel`。

## SDK 设计

建议为常见语言提供薄 SDK。SDK 不实现 TLS，只负责：

- 参数对象。
- 请求体流转换。
- 响应体流转换。
- 错误码映射。
- 自动启动和管理本地服务进程。
- 健康检查和版本检查。

SDK 调用示例：

```python
client = TLSRequester(profile="chrome_124")

with open("payload.bin", "rb") as f:
    resp = client.request(
        "POST",
        "https://example.com/upload",
        headers={"content-type": "application/octet-stream"},
        body=f,
        stream=True,
    )

    for chunk in resp.iter_bytes():
        handle(chunk)
```

## 安全边界

由于该工具能发起任意请求，需要明确安全边界：

- 本地服务默认只监听 `127.0.0.1` 或 Unix Socket。
- 支持 token 鉴权，避免被本机其他进程滥用。
- 文件 body 输入默认关闭，启用时限制 allowlist 目录。
- 限制最大并发、最大 header、最大 body buffer。
- 禁止默认跟随重定向到内网地址，可配置 SSRF 防护。
- 日志中默认不记录完整 header、cookie、authorization 和 body。

## 可观测性

建议内置：

- request id。
- structured log。
- Prometheus metrics。
- pprof，仅本地启用。
- trace timings。

指标示例：

- `requests_total`
- `requests_inflight`
- `request_duration_seconds`
- `tls_handshake_duration_seconds`
- `response_bytes_total`
- `connection_reuse_total`
- `errors_total{code=...}`

## Go 内部模块划分

建议目录结构：

```text
cmd/
  tls-requester-server/
  tls-requester-cli/
  tls-requester-shared/
internal/
  api/
    httpapi/
    grpcapi/
    cabi/
  engine/
  transport/
    utlsdialer/
    http1/
    http2/
  fingerprint/
  proxy/
  stream/
  config/
  metrics/
pkg/
  requester/
```

模块职责：

- `fingerprint`：TLS、HTTP/2、header order profile 定义和匹配。
- `utlsdialer`：封装 TCP、proxy、uTLS handshake、ALPN。
- `transport`：HTTP 请求发送和连接复用。
- `engine`：请求生命周期、上下文、重试、超时、流式转发。
- `api`：本地服务、gRPC、C ABI 等外部接口。
- `stream`：二进制流、NDJSON frame、backpressure。

## 实现路线

### 阶段 1：最小可用版本

- Go package 实现单次请求。
- uTLS 支持 Chrome / Firefox profile。
- 支持 HTTP/1.1 和 HTTP/2 ALPN。
- 支持二进制 request body。
- 支持 buffered response。
- 提供 CLI 做验证。

### 阶段 2：本地服务 API

- HTTP JSON API。
- base64 body 输入输出。
- 结构化错误。
- 基础连接池。
- 代理支持。
- 分阶段超时和取消。

### 阶段 3：流式能力

- request body chunked 输入。
- response NDJSON frame 流式输出。
- 非 2xx 响应继续输出 body。
- `stream_idle_timeout_ms` 控制流式空闲中断。
- backpressure。
- 大文件上传下载测试。
- SDK 流式封装。

### 阶段 4：指纹增强

- 自定义 HTTP/2 SETTINGS。
- header order 控制。
- profile 管理和版本化。
- 指纹回归测试。
- 随机化策略，但必须可复现和可关闭。

### 阶段 5：动态库和多语言 SDK

- C ABI。
- Python / Node.js SDK。
- Java / C# / Rust 视需求补充。
- 自动启动本地服务模式。
- 跨平台构建。

## 测试策略

需要覆盖：

- TLS profile 是否按预期生成 ClientHello。
- ALPN 协商结果。
- HTTP/2 SETTINGS 和 header order。
- 二进制 body 原样传输。
- 二进制响应原样返回。
- 非 2xx JSON 响应保留 status、headers 和 body。
- 非 JSON 错误页不触发底层解析错误。
- 大响应流式读取不爆内存。
- 流式响应 idle timeout 能中断长期无数据连接。
- 长时间持续输出数据的流式响应不会被默认 total timeout 误杀。
- 慢消费者 backpressure。
- 代理连接。
- 超时、取消、远端断连。
- 连接池隔离，不同 profile 不串用连接。
- C ABI 内存释放。

建议增加端到端测试服务：

- echo headers。
- echo binary body hash。
- stream response。
- delayed response。
- HTTP/2 frame 检查。
- TLS fingerprint capture。

## 关键设计取舍

默认推荐方案：

- 对外主接口使用本地服务模式。
- 首版使用 HTTP JSON API，快速完成跨语言接入。
- 流式接口使用 NDJSON frame。
- 高性能场景追加二进制 frame 协议。
- 动态库作为补充交付形态，不作为首选。
- TLS profile、HTTP/2 profile、header order profile 分开建模，但在连接池 key 中共同参与隔离。

这个路线可以先保证可用性和跨语言易接入，再逐步补齐浏览器级指纹一致性和极限吞吐能力。
