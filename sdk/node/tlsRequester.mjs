import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createServer } from 'node:net';
import { fileURLToPath } from 'node:url';
import { dirname, resolve } from 'node:path';

const __filename = fileURLToPath(import.meta.url);
const __dirname = dirname(__filename);
const repoRoot = resolve(__dirname, '../..');

const defaultTimeouts = {
  connect_timeout_ms: 10000,
  tls_timeout_ms: 10000,
  response_header_timeout_ms: 30000,
  stream_idle_timeout_ms: 60000,
  total_timeout_ms: 0,
};

export class TLSRequester {
  constructor(options = {}) {
    this.settings = {
      host: '127.0.0.1',
      port: 0,
      baseURL: '',
      authToken: '',
      autoStart: true,
      binaryPath: '',
      configPath: '',
      startupTimeoutMs: 5000,
      defaultTLSProfile: 'chrome',
      defaultHeaders: {},
      defaultTimeouts,
      ...options,
    };
    this.child = null;
    this.baseURL = this.settings.baseURL || '';
    this.started = false;
  }

  async request(configOrURL, config = {}) {
    const requestConfig = normalizeConfig(configOrURL, config);
    const payload = await this.#makePayload(requestConfig);
    const response = await this.#post('/v1/request', payload);
    if (!response.ok) {
      throw await makeHTTPError(response);
    }
    const data = await response.json();
    return transformBufferedResponse(data, requestConfig);
  }

  async *stream(configOrURL, config = {}) {
    const requestConfig = normalizeConfig(configOrURL, config);
    const payload = await this.#makePayload({ ...requestConfig, stream: true });
    const response = await this.#post('/v1/request', payload);
    if (!response.ok) {
      throw await makeHTTPError(response);
    }
    yield* readNDJSON(response);
  }

  get(url, config = {}) {
    return this.request(url, { ...config, method: 'GET' });
  }

  delete(url, config = {}) {
    return this.request(url, { ...config, method: 'DELETE' });
  }

  head(url, config = {}) {
    return this.request(url, { ...config, method: 'HEAD' });
  }

  options(url, config = {}) {
    return this.request(url, { ...config, method: 'OPTIONS' });
  }

  post(url, data, config = {}) {
    return this.request(url, { ...config, method: 'POST', data });
  }

  put(url, data, config = {}) {
    return this.request(url, { ...config, method: 'PUT', data });
  }

  patch(url, data, config = {}) {
    return this.request(url, { ...config, method: 'PATCH', data });
  }

  async start() {
    if (this.baseURL) {
      this.started = true;
      return;
    }
    if (this.started) {
      return;
    }
    const port = this.settings.port || await getFreePort(this.settings.host);
    const binaryPath = this.settings.binaryPath || detectServerBinary();
    const args = ['-listen', `${this.settings.host}:${port}`];
    if (this.settings.configPath) {
      args.push('-config', this.settings.configPath);
    }
    this.child = spawn(binaryPath, args, {
      cwd: repoRoot,
      stdio: ['ignore', 'ignore', 'pipe'],
      windowsHide: true,
    });
    this.child.stderr.on('data', chunk => {
      if (this.settings.onLog) {
        this.settings.onLog(String(chunk));
      }
    });
    this.child.once('exit', (code, signal) => {
      this.started = false;
      if (this.settings.onExit) {
        this.settings.onExit({ code, signal });
      }
    });
    this.baseURL = `http://${this.settings.host}:${port}`;
    await waitForHealth(this.baseURL, this.settings.startupTimeoutMs);
    this.started = true;
  }

  async stop() {
    if (!this.child) {
      return;
    }
    const child = this.child;
    this.child = null;
    child.kill();
    await Promise.race([
      once(child, 'exit'),
      new Promise(resolve => setTimeout(resolve, 2000)),
    ]);
    this.started = false;
  }

  async #makePayload(config) {
    await this.#ensureStarted();
    const headers = {
      ...this.settings.defaultHeaders,
      ...(config.headers || {}),
    };
    const body = encodeBody(config.data ?? config.body, headers);
    return compactObject({
      method: (config.method || 'GET').toUpperCase(),
      url: absoluteURL(config.url, config.baseURL || this.settings.requestBaseURL),
      headers,
      body_encoding: body.encoding,
      body: body.body,
      tls_profile: config.tlsProfile || config.tls_profile || this.settings.defaultTLSProfile,
      http2_profile: config.http2Profile || config.http2_profile,
      header_order_profile: config.headerOrderProfile || config.header_order_profile,
      randomize_extension_order: config.randomizeExtensionOrder,
      tls_custom: config.tlsCustom || config.tls_custom,
      proxy: config.proxy,
      dns: config.dns,
      sni: config.sni,
      timeout_ms: config.timeout,
      timeouts: normalizeTimeouts(config.timeouts),
      stream: Boolean(config.stream),
      max_buffer_bytes: config.maxBufferBytes || config.max_buffer_bytes,
      read_chunk_bytes: config.readChunkBytes || config.read_chunk_bytes,
      auto_decompress: config.autoDecompress,
      insecure_skip_verify: config.insecureSkipVerify,
      disable_http2: config.disableHTTP2,
    });
  }

  async #post(path, payload) {
    await this.#ensureStarted();
    const headers = { 'content-type': 'application/json' };
    if (this.settings.authToken) {
      headers.authorization = `Bearer ${this.settings.authToken}`;
    }
    return fetch(`${this.baseURL}${path}`, {
      method: 'POST',
      headers,
      body: JSON.stringify(payload),
    });
  }

  async #ensureStarted() {
    if (this.baseURL || this.started || this.settings.autoStart === false) {
      if (!this.baseURL && this.settings.autoStart === false) {
        throw new Error('TLSRequester is not started and no baseURL was provided');
      }
      return;
    }
    await this.start();
  }
}

export function create(options = {}) {
  const client = new TLSRequester(options);
  const callable = client.request.bind(client);
  callable.request = client.request.bind(client);
  callable.stream = client.stream.bind(client);
  callable.get = client.get.bind(client);
  callable.delete = client.delete.bind(client);
  callable.head = client.head.bind(client);
  callable.options = client.options.bind(client);
  callable.post = client.post.bind(client);
  callable.put = client.put.bind(client);
  callable.patch = client.patch.bind(client);
  callable.start = client.start.bind(client);
  callable.stop = client.stop.bind(client);
  callable.client = client;
  return callable;
}

export const tlsRequester = create();
export default tlsRequester;

function normalizeConfig(configOrURL, config) {
  if (typeof configOrURL === 'string') {
    return { ...config, url: configOrURL };
  }
  return { ...(configOrURL || {}) };
}

function absoluteURL(url, baseURL) {
  if (!url) {
    throw new Error('request url is required');
  }
  if (/^https?:\/\//i.test(url)) {
    return url;
  }
  if (!baseURL) {
    throw new Error('relative url requires baseURL');
  }
  return new URL(url, baseURL).toString();
}

function encodeBody(value, headers) {
  if (value === undefined || value === null) {
    return {};
  }
  if (Buffer.isBuffer(value)) {
    return { encoding: 'base64', body: value.toString('base64') };
  }
  if (value instanceof Uint8Array) {
    return { encoding: 'base64', body: Buffer.from(value).toString('base64') };
  }
  if (typeof value === 'string') {
    return { encoding: 'raw', body: value };
  }
  if (!hasHeader(headers, 'content-type')) {
    headers['content-type'] = 'application/json';
  }
  return { encoding: 'raw', body: JSON.stringify(value) };
}

function transformBufferedResponse(response, config) {
  const raw = response.body ? Buffer.from(response.body, 'base64') : Buffer.alloc(0);
  const contentType = firstHeader(response.headers, 'content-type');
  let data = raw;
  const responseType = config.responseType || 'auto';
  if (responseType === 'json' || (responseType === 'auto' && contentType.includes('application/json'))) {
    data = raw.length ? JSON.parse(raw.toString('utf8')) : null;
  } else if (responseType === 'text') {
    data = raw.toString(config.responseEncoding || 'utf8');
  }
  return {
    status: response.status,
    statusText: String(response.status),
    headers: response.headers || {},
    data,
    rawBody: raw,
    bodyEncoding: response.body_encoding,
    tls: response.tls,
    timings: response.timings,
    requestId: response.request_id,
    config,
  };
}

async function* readNDJSON(response) {
  const decoder = new TextDecoder();
  let buffer = '';
  for await (const chunk of response.body) {
    buffer += decoder.decode(chunk, { stream: true });
    let index;
    while ((index = buffer.indexOf('\n')) >= 0) {
      const line = buffer.slice(0, index).trim();
      buffer = buffer.slice(index + 1);
      if (line) {
        yield JSON.parse(line);
      }
    }
  }
  buffer += decoder.decode();
  if (buffer.trim()) {
    yield JSON.parse(buffer);
  }
}

function detectServerBinary() {
  const suffix = platformSuffix();
  const exe = process.platform === 'win32' ? '.exe' : '';
  const candidate = resolve(repoRoot, 'bin', `tls-requester-server_${suffix}${exe}`);
  return candidate;
}

function platformSuffix() {
  if (process.platform === 'linux' && process.arch === 'x64') {
    return 'linux_amd64';
  }
  if (process.platform === 'win32' && process.arch === 'x64') {
    return 'windows_amd64';
  }
  if (process.platform === 'android' && process.arch === 'arm64') {
    return 'android_arm64';
  }
  throw new Error(`unsupported platform: ${process.platform}/${process.arch}`);
}

function normalizeTimeouts(timeouts) {
  if (!timeouts) {
    return undefined;
  }
  return compactObject({
    connect_timeout_ms: timeouts.connectTimeoutMS ?? timeouts.connect_timeout_ms,
    tls_timeout_ms: timeouts.tlsTimeoutMS ?? timeouts.tls_timeout_ms,
    response_header_timeout_ms: timeouts.responseHeaderTimeoutMS ?? timeouts.response_header_timeout_ms,
    stream_idle_timeout_ms: timeouts.streamIdleTimeoutMS ?? timeouts.stream_idle_timeout_ms,
    total_timeout_ms: timeouts.totalTimeoutMS ?? timeouts.total_timeout_ms,
  });
}

function compactObject(value) {
  const out = {};
  for (const [key, item] of Object.entries(value)) {
    if (item !== undefined && item !== null && item !== '') {
      out[key] = item;
    }
  }
  return out;
}

function hasHeader(headers, target) {
  return Object.keys(headers).some(key => key.toLowerCase() === target);
}

function firstHeader(headers, target) {
  if (!headers) {
    return '';
  }
  const key = Object.keys(headers).find(item => item.toLowerCase() === target);
  const value = key ? headers[key] : '';
  return Array.isArray(value) ? String(value[0] || '') : String(value || '');
}

async function makeHTTPError(response) {
  let detail;
  try {
    detail = await response.json();
  } catch {
    detail = await response.text();
  }
  const error = new Error(`tls-requester HTTP API failed with status ${response.status}`);
  error.status = response.status;
  error.detail = detail;
  return error;
}

async function waitForHealth(baseURL, timeoutMs) {
  const deadline = Date.now() + timeoutMs;
  let lastError;
  while (Date.now() < deadline) {
    try {
      const response = await fetch(`${baseURL}/healthz`);
      if (response.ok) {
        return;
      }
    } catch (error) {
      lastError = error;
    }
    await new Promise(resolve => setTimeout(resolve, 100));
  }
  throw new Error(`tls-requester server did not become healthy: ${lastError?.message || 'timeout'}`);
}

function getFreePort(host) {
  return new Promise((resolvePort, reject) => {
    const server = createServer();
    server.once('error', reject);
    server.listen(0, host, () => {
      const address = server.address();
      server.close(() => resolvePort(address.port));
    });
  });
}
