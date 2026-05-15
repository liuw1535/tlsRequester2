# TLS 指纹请求器使用文档

## 1. 编译

Linux / macOS / WSL:

```bash
./build.sh
```

Windows CMD:

```bat
build.bat
```

脚本会使用以下优化参数编译：

- `-trimpath`：去除本地路径信息。
- `-buildvcs=false`：当前目录不是完整 Git 仓库时也能稳定编译。
- `-ldflags "-s -w"`：去除符号表和 DWARF 调试信息，减小二进制体积。
- `CGO_ENABLED=0`：生成更容易分发的静态 Go 二进制。

脚本默认会把 Go 的构建缓存、模块缓存和临时编译目录放到 `.cache/` 下，避免系统临时目录空间不足。你也可以通过环境变量覆盖 `GOCACHE`、`GOMODCACHE`、`GOTMPDIR`。

输出文件位于 `bin/`：

```text
tls-requester-server_linux_amd64
tls-requester-cli_linux_amd64
tls-requester-server_windows_amd64.exe
tls-requester-cli_windows_amd64.exe
tls-requester-server_android_arm64
tls-requester-cli_android_arm64
```

## 2. 启动本地服务

```bash
./bin/tls-requester-server_linux_amd64 -listen 127.0.0.1:9443
```

使用配置文件启动：

```bash
./bin/tls-requester-server_linux_amd64 -config configs/example.json
```

健康检查：

```bash
curl http://127.0.0.1:9443/healthz
```

返回：

```json
{"ok":true}
```

## 3. DNS 配置

DNS 服务器可以在全局配置里设置：

```json
{
  "client": {
    "dns": {
      "servers": ["1.1.1.1:53", "8.8.8.8:53"],
      "timeout_ms": 5000
    }
  }
}
```

也可以在单次请求里覆盖：

```json
{
  "method": "GET",
  "url": "https://example.com",
  "dns": {
    "servers": ["9.9.9.9:53"],
    "timeout_ms": 3000
  }
}
```

## 4. HTTP API

### 4.1 普通请求

```bash
curl -X POST http://127.0.0.1:9443/v1/request \
  -H "content-type: application/json" \
  -d '{
    "method": "GET",
    "url": "https://example.com",
    "tls_profile": "chrome",
    "timeout_ms": 30000
  }'
```

响应体会以 base64 返回。非 2xx HTTP 状态不会被当作传输错误，只要远端返回了合法 HTTP 响应，就会保留 `status`、`headers` 和 `body`。

### 4.2 二进制请求 body

```json
{
  "method": "POST",
  "url": "https://example.com/upload",
  "headers": {
    "content-type": "application/octet-stream"
  },
  "body_encoding": "base64",
  "body": "AAECAwQ=",
  "tls_profile": "chrome"
}
```

### 4.3 流式响应

```bash
curl -N -X POST http://127.0.0.1:9443/v1/request \
  -H "content-type: application/json" \
  -d '{
    "method": "GET",
    "url": "https://example.com/large-file",
    "stream": true,
    "read_chunk_bytes": 32768,
    "timeouts": {
      "stream_idle_timeout_ms": 60000,
      "total_timeout_ms": 0
    }
  }'
```

返回格式是 NDJSON：

```json
{"type":"headers","status":200,"headers":{"content-type":["application/octet-stream"]}}
{"type":"data","encoding":"base64","data":"AAECAwQ="}
{"type":"end","bytes_read":4,"timings":{"total_ms":120}}
```

如果流式响应超过 `stream_idle_timeout_ms` 没有新数据，会返回：

```json
{"type":"error","bytes_read":0,"error":{"code":"stream_idle_timeout","phase":"response_body"}}
```

## 5. TLS 指纹参数

常用 profile：

- `chrome`
- `chrome_124`
- `firefox`
- `safari`
- `ios_safari`
- `edge`
- `chrome_android`
- `randomized`
- `golang`

示例：

```json
{
  "method": "GET",
  "url": "https://example.com",
  "tls_profile": "chrome",
  "randomize_extension_order": false,
  "disable_http2": false
}
```

当前实现已使用 uTLS 控制 ClientHello 和 ALPN。

Chrome / Edge TLS profile 默认会同时启用 Chrome 风格的 HTTP/2 profile，包括 SETTINGS 顺序和值、初始 WINDOW_UPDATE、pseudo-header 顺序和常用浏览器请求头默认值。需要回退到 Go 标准 HTTP/2 行为时，可以显式设置：

```js
const resp = await tlsRequester.get('https://example.com', {
  tlsProfile: 'chrome',
  http2Profile: 'golang',
});
```

## 6. 超时参数

推荐使用分阶段超时：

```json
{
  "timeouts": {
    "connect_timeout_ms": 10000,
    "tls_timeout_ms": 10000,
    "response_header_timeout_ms": 30000,
    "stream_idle_timeout_ms": 60000,
    "total_timeout_ms": 0
  }
}
```

说明：

- `connect_timeout_ms`：TCP 或代理连接超时。
- `tls_timeout_ms`：TLS 握手超时。
- `response_header_timeout_ms`：等待响应 header 超时。
- `stream_idle_timeout_ms`：流式读取时，两次 body 数据之间的最大空闲时间。
- `total_timeout_ms`：请求总时长。流式请求建议保持 `0`，避免正常长流被误杀。

## 7. Node.js ESM 封装

封装文件：

```text
sdk/node/tlsRequester.mjs
```

要求 Node.js 18+，因为封装使用了原生 `fetch` 和 ESM `import`。

它会自动检测当前平台并使用对应 server 二进制：

- Linux x64 -> `bin/tls-requester-server_linux_amd64`
- Windows x64 -> `bin/tls-requester-server_windows_amd64.exe`
- Android arm64 -> `bin/tls-requester-server_android_arm64`

### 7.1 基础用法

```js
import tlsRequester from './sdk/node/tlsRequester.mjs';

const resp = await tlsRequester.get('https://example.com', {
  tlsProfile: 'chrome',
  responseType: 'text',
});

console.log(resp.status);
console.log(resp.tls);
console.log(resp.data);

await tlsRequester.stop();
```

### 7.2 创建独立 client

```js
import { TLSRequester } from './sdk/node/tlsRequester.mjs';

const client = new TLSRequester({
  defaultTLSProfile: 'chrome',
  defaultHeaders: {
    'user-agent': 'Mozilla/5.0'
  }
});

const resp = await client.request({
  method: 'GET',
  url: 'https://example.com',
  responseType: 'text',
  timeouts: {
    connectTimeoutMS: 10000,
    tlsTimeoutMS: 10000,
    responseHeaderTimeoutMS: 30000
  }
});

console.log(resp.data);
await client.stop();
```

### 7.3 POST JSON

```js
const resp = await client.post('https://httpbin.org/post', {
  hello: 'world'
}, {
  tlsProfile: 'chrome',
  responseType: 'json'
});

console.log(resp.status);
console.log(resp.data);
```

### 7.4 POST 二进制

```js
import { readFile } from 'node:fs/promises';

const payload = await readFile('./payload.bin');

const resp = await client.post('https://example.com/upload', payload, {
  headers: {
    'content-type': 'application/octet-stream'
  },
  responseType: 'arraybuffer'
});

console.log(resp.rawBody.length);
```

### 7.5 流式读取

```js
for await (const frame of client.stream({
  method: 'GET',
  url: 'https://example.com/large-file',
  tlsProfile: 'chrome',
  readChunkBytes: 32768,
  timeouts: {
    streamIdleTimeoutMS: 60000,
    totalTimeoutMS: 0
  }
})) {
  if (frame.type === 'headers') {
    console.log(frame.status, frame.headers);
  }
  if (frame.type === 'data') {
    const chunk = Buffer.from(frame.data, 'base64');
    console.log('chunk bytes:', chunk.length);
  }
  if (frame.type === 'error') {
    throw new Error(`${frame.error.code}: ${frame.error.message}`);
  }
}
```

### 7.6 使用已启动的 server

```js
import { TLSRequester } from './sdk/node/tlsRequester.mjs';

const client = new TLSRequester({
  baseURL: 'http://127.0.0.1:9443',
  autoStart: false
});

const resp = await client.get('https://example.com', {
  responseType: 'text'
});
```

## 8. 代理

```json
{
  "method": "GET",
  "url": "https://example.com",
  "proxy": {
    "url": "socks5h://127.0.0.1:1080",
    "resolve": "proxy"
  }
}
```

支持：

- HTTPS 请求通过 `http://` 或 `https://` 代理 CONNECT。
- SOCKS5 / SOCKS5h。
- `socks5h` 或 `resolve: "proxy"` 可让代理侧解析域名，避免本地 DNS 泄漏。

## 9. 返回对象

Node buffered 请求返回：

```js
{
  status: 200,
  statusText: '200',
  headers: {},
  data: {},       // 根据 responseType 转换
  rawBody: Buffer,
  tls: {
    alpn: 'h2',
    profile: 'chrome',
    reused: false
  },
  timings: {
    dns_ms: 1,
    connect_ms: 2,
    tls_ms: 8,
    ttfb_ms: 40,
    total_ms: 45
  },
  requestId: 'req_...'
}
```

`responseType` 可选：

- `auto`：默认值，`application/json` 自动解析 JSON，否则返回 `Buffer`。
- `json`
- `text`
- `arraybuffer`

## 10. 常见问题

### Android arm64 编译

当前项目是纯 Go 网络程序，脚本使用 `CGO_ENABLED=0 GOOS=android GOARCH=arm64` 编译。如果后续引入需要 cgo 的依赖，Android 编译需要配置 NDK toolchain。

### 流式请求为什么不默认设置总超时

长连接、SSE、AI streaming、大文件下载都可能持续很久。流式模式建议使用 `stream_idle_timeout_ms` 控制无数据空闲时间，`total_timeout_ms` 保持 `0`。

### 为什么 HTTP 404/500 不抛异常

底层请求器只区分“有合法 HTTP 响应”和“传输层失败”。404/500 是合法 HTTP 响应，会保留 status、headers、body。上层 SDK 可以按业务需要自行把非 2xx 映射成异常。
