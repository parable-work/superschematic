import { createHash, createHmac } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import {
  DEFAULT_PAGE_SIZE,
  ObjectNotFoundError,
  checkObjectName,
  checkSignedUrlOptions,
  type Bucket,
  type BucketBody,
  type BucketObject,
  type BucketRead,
  type ListOptions,
  type ListPage,
  type PutOptions,
  type PutResult,
  type SignedUrlOptions,
} from './bucket.js';
import { bodyBytes, CONTROL, checkSegments, failure, httpObject, xmlEntries, xmlText, type FetchLike, type StackEnvLike } from './bucket-http.js';
import type { BucketConnection } from './stackconfig.js';

/*
A bucket on Amazon S3, or on a store that speaks its API, such as R2 or
MinIO (#1088), which openBucket (./buckets) opens for a connection whose
provider is s3, as the Go runtime's S3Bucket and the Rust runtime's
bucket-s3 feature do. It calls S3's REST API with fetch, signing each
request with Signature Version 4, as the identity the AWS SDKs' default
chain finds (awsCredentials): the workload holds no key the connection
names. Bun's S3Client is not used: it sends no If-None-Match and signs no
PUT URL's Content-Type.

put reads its body whole and sends one request: a large object goes to the
bucket from the browser, through a signed URL, rather than through the
server. A put with ifAbsent sends If-None-Match: *, so the store writes
only when the name is free; the put then reads the object that is there
and answers it with created: false (D142). A put's answer has no updated.
A list's objects carry no content type, which S3's list does not answer.
delete heads the object first, since S3 deletes a missing object without a
word. A signed URL is a V4 presigned one, with the Content-Type a PUT must
send among its signed headers.
*/

/** The keys an S3 request is signed with. */
export interface AwsCredentials {
  readonly accessKeyId: string;
  readonly secretAccessKey: string;
  readonly sessionToken?: string;
  /** When the keys stop working; absent for keys that do not. */
  readonly expires?: Date;
}

/** How long before keys expire they are fetched again. */
const REFRESH_MS = 5 * 60 * 1000;

/**
 * The source of the keys S3 requests are signed with, as the AWS SDKs'
 * default chain finds them, from the first of these the environment names:
 * AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY (with AWS_SESSION_TOKEN); a
 * web identity token (AWS_WEB_IDENTITY_TOKEN_FILE and AWS_ROLE_ARN), which
 * STS exchanges for keys; a container's credentials endpoint
 * (AWS_CONTAINER_CREDENTIALS_RELATIVE_URI or _FULL_URI); and otherwise the
 * instance's metadata service (IMDSv2). Keys that expire are fetched again
 * five minutes before they do.
 */
export function awsCredentials(region: string, env: StackEnvLike, fetcher: FetchLike = fetch): () => Promise<AwsCredentials> {
  let cached: AwsCredentials | undefined;
  let pending: Promise<AwsCredentials> | undefined;
  const getenv = (name: string): string => env[name] ?? '';
  const ok = async (response: Response, what: string): Promise<Response> => {
    if (!response.ok) throw new Error(`${what}: ${response.status} ${response.statusText}`);
    return response;
  };
  const metadataKeys = async (response: Response, what: string): Promise<AwsCredentials> => {
    const keys = (await (await ok(response, what)).json()) as { AccessKeyId?: string; SecretAccessKey?: string; Token?: string; Expiration?: string };
    if (!keys.AccessKeyId || !keys.SecretAccessKey) throw new Error(`${what} answered no keys`);
    return {
      accessKeyId: keys.AccessKeyId,
      secretAccessKey: keys.SecretAccessKey,
      ...(keys.Token ? { sessionToken: keys.Token } : {}),
      ...(keys.Expiration ? { expires: new Date(keys.Expiration) } : {}),
    };
  };
  const fetchKeys = async (): Promise<AwsCredentials> => {
    if (getenv('AWS_WEB_IDENTITY_TOKEN_FILE') !== '' && getenv('AWS_ROLE_ARN') !== '') {
      const token = (await readFile(getenv('AWS_WEB_IDENTITY_TOKEN_FILE'), 'utf8')).trim();
      const form = new URLSearchParams({
        Action: 'AssumeRoleWithWebIdentity',
        Version: '2011-06-15',
        RoleArn: getenv('AWS_ROLE_ARN'),
        RoleSessionName: getenv('AWS_ROLE_SESSION_NAME') || `superschematic-${Math.floor(Date.now() / 1000)}`,
        WebIdentityToken: token,
      });
      const endpoint = (getenv('AWS_ENDPOINT_URL_STS') || `https://sts.${region}.amazonaws.com`).replace(/\/+$/u, '');
      const response = await ok(
        await fetcher(`${endpoint}/`, { method: 'POST', headers: { 'content-type': 'application/x-www-form-urlencoded' }, body: form.toString() }),
        'STS AssumeRoleWithWebIdentity'
      );
      const xml = await response.text();
      const accessKeyId = xmlText(xml, 'AccessKeyId');
      const secretAccessKey = xmlText(xml, 'SecretAccessKey');
      if (!accessKeyId || !secretAccessKey) throw new Error('STS AssumeRoleWithWebIdentity answered no keys');
      const sessionToken = xmlText(xml, 'SessionToken');
      const expiration = xmlText(xml, 'Expiration');
      return { accessKeyId, secretAccessKey, ...(sessionToken ? { sessionToken } : {}), ...(expiration ? { expires: new Date(expiration) } : {}) };
    }
    const relative = getenv('AWS_CONTAINER_CREDENTIALS_RELATIVE_URI');
    const full = getenv('AWS_CONTAINER_CREDENTIALS_FULL_URI');
    if (relative !== '' || full !== '') {
      let authorization = getenv('AWS_CONTAINER_AUTHORIZATION_TOKEN');
      const file = getenv('AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE');
      if (file !== '') authorization = (await readFile(file, 'utf8')).trim();
      const response = await fetcher(relative !== '' ? `http://169.254.170.2${relative}` : full, {
        headers: authorization !== '' ? { authorization } : {},
      });
      return metadataKeys(response, "the container's credentials endpoint");
    }
    if (getenv('AWS_EC2_METADATA_DISABLED').toLowerCase() === 'true') {
      throw new Error('no AWS credentials: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or run with a web identity, a container\'s or the instance\'s role');
    }
    const imds = (getenv('AWS_EC2_METADATA_SERVICE_ENDPOINT') || 'http://169.254.169.254').replace(/\/+$/u, '');
    const signal = AbortSignal.timeout(5000);
    let token: string;
    try {
      token = await (
        await ok(await fetcher(`${imds}/latest/api/token`, { method: 'PUT', headers: { 'x-aws-ec2-metadata-token-ttl-seconds': '21600' }, signal }), 'IMDS')
      ).text();
    } catch (error) {
      throw new Error("no AWS credentials in the environment, and the instance's metadata service answers none", { cause: error });
    }
    const headers = { 'x-aws-ec2-metadata-token': token };
    const roles = await (await ok(await fetcher(`${imds}/latest/meta-data/iam/security-credentials/`, { headers, signal }), "the instance's role")).text();
    const role = roles.trim().split('\n')[0] ?? '';
    if (role === '') throw new Error('the instance has no role');
    return metadataKeys(await fetcher(`${imds}/latest/meta-data/iam/security-credentials/${role}`, { headers, signal }), "the instance's metadata service");
  };
  return async () => {
    const id = getenv('AWS_ACCESS_KEY_ID');
    const secret = getenv('AWS_SECRET_ACCESS_KEY');
    if (id !== '' && secret !== '') {
      const sessionToken = getenv('AWS_SESSION_TOKEN');
      return { accessKeyId: id, secretAccessKey: secret, ...(sessionToken !== '' ? { sessionToken } : {}) };
    }
    if (cached && (cached.expires === undefined || cached.expires.getTime() - Date.now() > REFRESH_MS)) return cached;
    pending ??= fetchKeys()
      .then(keys => (cached = keys))
      .catch((error: unknown) => {
        throw new Error('AWS credentials', { cause: error });
      })
      .finally(() => {
        pending = undefined;
      });
    return pending;
  };
}

const EMPTY_SHA256 = 'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855';

/** S3's URI encoding: every byte but A-Z, a-z, 0-9, -, ., _ and ~ as %XX, and / too unless keepSlash. */
export function s3Escape(value: string, keepSlash = false): string {
  let out = '';
  for (const byte of new TextEncoder().encode(value)) {
    const c = String.fromCharCode(byte);
    if (/[A-Za-z0-9\-._~]/u.test(c) || (keepSlash && c === '/')) out += c;
    else out += `%${byte.toString(16).toUpperCase().padStart(2, '0')}`;
  }
  return out;
}

/** A query as a V4 signature covers it: each name and value S3-escaped, in order. */
function canonicalQuery(query: readonly (readonly [string, string])[]): string {
  return query
    .map(([name, value]) => `${s3Escape(name)}=${s3Escape(value)}`)
    .sort()
    .join('&');
}

function sha256Hex(data: Uint8Array | string): string {
  return createHash('sha256').update(data).digest('hex');
}

/** The scope and signature of canonicalRequest made at stamp in region for s3. */
function signature(secret: string, region: string, stamp: string, canonicalRequest: string): { scope: string; signature: string } {
  const day = stamp.slice(0, 8);
  const scope = `${day}/${region}/s3/aws4_request`;
  const stringToSign = ['AWS4-HMAC-SHA256', stamp, scope, sha256Hex(canonicalRequest)].join('\n');
  let key: Buffer = Buffer.from(`AWS4${secret}`);
  for (const part of [day, region, 's3', 'aws4_request']) key = createHmac('sha256', key).update(part).digest();
  return { scope, signature: createHmac('sha256', key).update(stringToSign).digest('hex') };
}

/** A signature's time, 20060102T150405Z. */
function stampOf(date: Date): string {
  return date.toISOString().replace(/[-:]/gu, '').replace(/\.\d{3}/u, '');
}

/** What signs a request or a URL. */
interface Target {
  readonly method: string;
  /** The URL, whose path is S3-escaped. */
  readonly url: URL;
  readonly query: readonly (readonly [string, string])[];
}

/**
 * The headers of a V4-signed request (the Authorization header): it
 * signs host, x-amz-date, x-amz-content-sha256, x-amz-security-token, and
 * content-type and if-none-match when headers hold them.
 */
export function signV4(target: Target, headers: Record<string, string>, credentials: AwsCredentials, region: string, payloadHash: string, now: Date): Record<string, string> {
  const stamp = stampOf(now);
  const all: Record<string, string> = { ...headers, 'x-amz-date': stamp, 'x-amz-content-sha256': payloadHash };
  if (credentials.sessionToken) all['x-amz-security-token'] = credentials.sessionToken;
  const signedHeaders: [string, string][] = [['host', target.url.host]];
  for (const [name, value] of Object.entries(all)) {
    const lower = name.toLowerCase();
    if (lower.startsWith('x-amz-') || lower === 'content-type' || lower === 'if-none-match') signedHeaders.push([lower, value.trim()]);
  }
  signedHeaders.sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0));
  const signed = signedHeaders.map(([name]) => name).join(';');
  const canonicalRequest = [
    target.method,
    target.url.pathname,
    canonicalQuery(target.query),
    signedHeaders.map(([name, value]) => `${name}:${value}\n`).join(''),
    signed,
    payloadHash,
  ].join('\n');
  const signing = signature(credentials.secretAccessKey, region, stamp, canonicalRequest);
  return {
    ...all,
    authorization: `AWS4-HMAC-SHA256 Credential=${credentials.accessKeyId}/${signing.scope}, SignedHeaders=${signed}, Signature=${signing.signature}`,
  };
}

/**
 * A V4 presigned URL (query-string authentication) for target, made at now
 * and living expiresInSeconds, with an unsigned payload: host, and
 * content-type when contentType is set, are its signed headers.
 */
export function presignV4(target: Target, credentials: AwsCredentials, region: string, contentType: string | undefined, expiresInSeconds: number, now: Date): string {
  const stamp = stampOf(now);
  const headers: [string, string][] = [['host', target.url.host]];
  if (contentType !== undefined) headers.unshift(['content-type', contentType.trim()]);
  const signed = headers.map(([name]) => name).join(';');
  const query: [string, string][] = [
    ['X-Amz-Algorithm', 'AWS4-HMAC-SHA256'],
    ['X-Amz-Credential', `${credentials.accessKeyId}/${stamp.slice(0, 8)}/${region}/s3/aws4_request`],
    ['X-Amz-Date', stamp],
    ['X-Amz-Expires', String(expiresInSeconds)],
    ['X-Amz-SignedHeaders', signed],
  ];
  if (credentials.sessionToken) query.push(['X-Amz-Security-Token', credentials.sessionToken]);
  const canonical = canonicalQuery(query);
  const canonicalRequest = [target.method, target.url.pathname, canonical, headers.map(([name, value]) => `${name}:${value}\n`).join(''), signed, 'UNSIGNED-PAYLOAD'].join(
    '\n'
  );
  const signing = signature(credentials.secretAccessKey, region, stamp, canonicalRequest);
  return `${target.url.protocol}//${target.url.host}${target.url.pathname}?${canonical}&X-Amz-Signature=${signing.signature}`;
}

/** What openS3Bucket takes beside the connection. */
export interface OpenS3BucketOptions {
  /** The environment the region and the credentials are read from; process.env by default. */
  readonly env?: StackEnvLike;
  readonly fetch?: FetchLike;
  /** The clock requests and URLs are signed with. */
  readonly now?: () => Date;
}

/** How many times a put with ifAbsent sends again after S3 answers 409, a conditional write of the name in flight. */
const CONFLICT_RETRIES = 5;

/**
 * Opens the bucket an s3 connection names: at its endpoint, or at S3's in
 * its region (its own, AWS_REGION's, AWS_DEFAULT_REGION's, or us-east-1),
 * as a path of the endpoint's URL unless pathStyle is false. Opening makes
 * no request; the first operation does.
 */
export function openS3Bucket(connection: BucketConnection, options: OpenS3BucketOptions = {}): Bucket {
  const env = options.env ?? (globalThis as { process?: { env?: StackEnvLike } }).process?.env ?? {};
  const region = connection.region || env.AWS_REGION || env.AWS_DEFAULT_REGION || 'us-east-1';
  const endpoint = new URL((connection.endpoint ?? `https://s3.${region}.amazonaws.com`).replace(/\/+$/u, ''));
  const fetcher = options.fetch ?? fetch;
  return new S3Bucket(connection.name, endpoint, connection.pathStyle ?? true, region, awsCredentials(region, env, fetcher), fetcher, options.now ?? (() => new Date()));
}

class S3Bucket implements Bucket {
  constructor(
    readonly name: string,
    private readonly endpoint: URL,
    private readonly pathStyle: boolean,
    private readonly region: string,
    private readonly credentials: () => Promise<AwsCredentials>,
    private readonly fetcher: FetchLike,
    private readonly now: () => Date
  ) {}

  #key(name: string): string {
    checkObjectName(name);
    checkSegments(name, 's3');
    return name;
  }

  #target(method: string, key: string, query: readonly (readonly [string, string])[] = []): Target {
    const url = new URL(this.endpoint.href);
    let path = url.pathname.replace(/\/+$/u, '');
    if (this.pathStyle) path += `/${this.name}`;
    else url.host = `${this.name}.${url.host}`;
    if (key !== '' || !this.pathStyle) path += `/${key}`;
    url.pathname = s3Escape(path, true);
    url.search = canonicalQuery(query);
    return { method, url, query };
  }

  async #send(target: Target, headers: Record<string, string> = {}, body?: Uint8Array): Promise<Response> {
    const credentials = await this.credentials();
    const signed = signV4(target, headers, credentials, this.region, body ? sha256Hex(body) : EMPTY_SHA256, this.now());
    return this.fetcher(target.url.href, { method: target.method, headers: signed, ...(body ? { body: body as Uint8Array<ArrayBuffer> } : {}) });
  }

  async put(name: string, body: BucketBody, options: PutOptions = {}): Promise<PutResult> {
    const key = this.#key(name);
    const contentType = options.contentType;
    if (contentType !== undefined && CONTROL.test(contentType)) throw new Error(`content type ${JSON.stringify(contentType)} holds a control character`);
    const bytes = await bodyBytes(body);
    const headers: Record<string, string> = {};
    if (contentType) headers['content-type'] = contentType;
    if (options.ifAbsent) headers['if-none-match'] = '*';
    for (let attempt = 0; ; attempt++) {
      const response = await this.#send(this.#target('PUT', key), headers, bytes);
      if (response.ok) {
        await response.body?.cancel();
        return { name, size: bytes.byteLength, ...(contentType ? { contentType } : {}), created: true };
      }
      if (options.ifAbsent && response.status === 409 && attempt < CONFLICT_RETRIES) {
        // Another conditional write of the name is in flight.
        await response.body?.cancel();
        await new Promise(resolve => setTimeout(resolve, (attempt + 1) * 50));
        continue;
      }
      if (options.ifAbsent && response.status === 412) {
        await response.body?.cancel();
        const held = await this.head(name);
        if (held === undefined) throw new Error(`bucket ${this.name}: object ${JSON.stringify(name)} was there when put looked and gone when it read it; put it again`);
        return { ...held, created: false };
      }
      throw await failure(this.name, `put ${name}`, response);
    }
  }

  async head(name: string): Promise<BucketObject | undefined> {
    const response = await this.#send(this.#target('HEAD', this.#key(name)));
    await response.body?.cancel();
    if (response.status === 404) return undefined;
    if (!response.ok) throw await failure(this.name, `head ${name}`, response);
    return httpObject(name, response.headers);
  }

  async get(name: string): Promise<BucketRead> {
    const response = await this.#send(this.#target('GET', this.#key(name)));
    if (response.status === 404) {
      await response.body?.cancel();
      throw new ObjectNotFoundError(this.name, name);
    }
    if (!response.ok || !response.body) throw await failure(this.name, `get ${name}`, response);
    return { object: httpObject(name, response.headers), body: response.body };
  }

  async delete(name: string): Promise<void> {
    // S3 deletes a missing object without a word.
    if ((await this.head(name)) === undefined) throw new ObjectNotFoundError(this.name, name);
    const response = await this.#send(this.#target('DELETE', this.#key(name)));
    await response.body?.cancel();
    if (response.status === 404) throw new ObjectNotFoundError(this.name, name);
    if (!response.ok) throw await failure(this.name, `delete ${name}`, response);
  }

  async list(options: ListOptions = {}): Promise<ListPage> {
    const pageSize = options.pageSize ?? DEFAULT_PAGE_SIZE;
    if (!Number.isInteger(pageSize) || pageSize <= 0) throw new Error(`a page holds ${pageSize} objects; want a whole number above 0`);
    const query: [string, string][] = [
      ['list-type', '2'],
      ['max-keys', String(pageSize)],
    ];
    if (options.prefix) query.push(['prefix', options.prefix]);
    if (options.pageToken) query.push(['start-after', options.pageToken]);
    const response = await this.#send(this.#target('GET', '', query));
    if (!response.ok) throw await failure(this.name, `list ${JSON.stringify(options.prefix ?? '')}`, response);
    const xml = await response.text();
    const objects: BucketObject[] = xmlEntries(xml, 'Contents').map(entry => {
      const modified = xmlText(entry, 'LastModified');
      return { name: xmlText(entry, 'Key') ?? '', size: Number(xmlText(entry, 'Size') ?? 0), ...(modified ? { updated: new Date(modified) } : {}) };
    });
    const truncated = xmlText(xml, 'IsTruncated') === 'true';
    const last = objects.at(-1);
    return { objects, ...(truncated && last ? { nextPageToken: last.name } : {}) };
  }

  async signedUrl(name: string, options: SignedUrlOptions): Promise<string> {
    const key = this.#key(name);
    checkSignedUrlOptions(options);
    if (options.contentType !== undefined && CONTROL.test(options.contentType)) {
      throw new Error(`content type ${JSON.stringify(options.contentType)} holds a control character`);
    }
    const credentials = await this.credentials();
    return presignV4(this.#target(options.method, key), credentials, this.region, options.contentType, options.expiresInSeconds, this.now());
  }
}
