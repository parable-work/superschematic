import { createHmac } from 'node:crypto';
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
import { s3Escape } from './bucket-s3.js';
import type { BucketConnection } from './stackconfig.js';

/*
A container on Azure Blob Storage (#1088), which openBucket (./buckets)
opens for a connection whose provider is azure, as the Go runtime's
AzureBucket and the Rust runtime's bucket-azure feature do. It calls the
Blob service's REST API with fetch, authorized as the environment says
(azureAuthOf): the workload holds no key the connection names.

put reads its body whole and sends one Put Blob: a large object goes to the
container from the browser, through a signed URL, rather than through the
server. A put with ifAbsent sends If-None-Match: *, so the service writes
only when the name is free; the put then reads the blob that is there and
answers it with created: false (D142). A list's page token is the service's
marker.

A signed URL is a service SAS, signed with the account key, or a user
delegation SAS, signed with a key the identity's token asks the service
for. A SAS signs no header, so a PUT URL that names a content type is
refused rather than made without one, and an upload through a PUT URL sends
x-ms-blob-type: BlockBlob, as Put Blob reads it.
*/

/** The Blob service version requests name, and a SAS's signed version. */
const VERSION = '2021-08-06';

/** The resource a token for Azure Storage names. */
const STORAGE_RESOURCE = 'https://storage.azure.com';

/**
 * How requests to a container are authorized, from the first of these the
 * environment names: an account key (AZURE_STORAGE_ACCOUNT_KEY, or
 * AZURE_STORAGE_ACCESS_KEY), which signs each request with Shared Key and a
 * URL with a service SAS; a shared access signature
 * (AZURE_STORAGE_SAS_TOKEN, or AZURE_STORAGE_SAS_KEY), which each request
 * carries and which signs no URL; and otherwise a bearer token:
 * AZURE_STORAGE_TOKEN, a client secret (AZURE_CLIENT_SECRET with
 * AZURE_CLIENT_ID and AZURE_TENANT_ID), a workload identity's federated
 * token (AZURE_FEDERATED_TOKEN_FILE with AZURE_CLIENT_ID and
 * AZURE_TENANT_ID), or a managed identity (IDENTITY_ENDPOINT and
 * IDENTITY_HEADER, or the instance's metadata service). A token signs a URL
 * with a user delegation SAS.
 */
type AzureAuth =
  | { readonly kind: 'key'; readonly key: Buffer }
  | { readonly kind: 'sas'; readonly sas: URLSearchParams }
  | { readonly kind: 'token'; readonly token: () => Promise<string> };

function azureAuthOf(env: StackEnvLike, fetcher: FetchLike): AzureAuth {
  const getenv = (name: string): string => env[name] ?? '';
  const key = getenv('AZURE_STORAGE_ACCOUNT_KEY') || getenv('AZURE_STORAGE_ACCESS_KEY');
  if (key !== '') return { kind: 'key', key: Buffer.from(key, 'base64') };
  const sas = getenv('AZURE_STORAGE_SAS_TOKEN') || getenv('AZURE_STORAGE_SAS_KEY');
  if (sas !== '') return { kind: 'sas', sas: new URLSearchParams(sas.replace(/^\?/u, '')) };
  let cached: { token: string; expires: number } | undefined;
  const fetchToken = async (): Promise<{ token: string; expires: number }> => {
    const clientId = getenv('AZURE_CLIENT_ID');
    const tenant = getenv('AZURE_TENANT_ID');
    let response: Response;
    const entra = (form: Record<string, string>): Promise<Response> => {
      const authority = (getenv('AZURE_AUTHORITY_HOST') || 'https://login.microsoftonline.com').replace(/\/+$/u, '');
      const body = new URLSearchParams({ ...form, grant_type: 'client_credentials', scope: `${STORAGE_RESOURCE}/.default` });
      return fetcher(`${authority}/${encodeURIComponent(tenant)}/oauth2/v2.0/token`, {
        method: 'POST',
        headers: { 'content-type': 'application/x-www-form-urlencoded' },
        body: body.toString(),
      });
    };
    if (getenv('AZURE_CLIENT_SECRET') !== '' && clientId !== '' && tenant !== '') {
      response = await entra({ client_id: clientId, client_secret: getenv('AZURE_CLIENT_SECRET') });
    } else if (getenv('AZURE_FEDERATED_TOKEN_FILE') !== '' && clientId !== '' && tenant !== '') {
      const assertion = (await readFile(getenv('AZURE_FEDERATED_TOKEN_FILE'), 'utf8')).trim();
      response = await entra({
        client_id: clientId,
        client_assertion_type: 'urn:ietf:params:oauth:client-assertion-type:jwt-bearer',
        client_assertion: assertion,
      });
    } else {
      const query = new URLSearchParams({ resource: STORAGE_RESOURCE, ...(clientId !== '' ? { client_id: clientId } : {}) });
      if (getenv('IDENTITY_ENDPOINT') !== '' && getenv('IDENTITY_HEADER') !== '') {
        query.set('api-version', '2019-08-01');
        response = await fetcher(`${getenv('IDENTITY_ENDPOINT')}?${query}`, { headers: { 'x-identity-header': getenv('IDENTITY_HEADER') } });
      } else {
        query.set('api-version', '2018-02-01');
        response = await fetcher(`http://169.254.169.254/metadata/identity/oauth2/token?${query}`, { headers: { metadata: 'true' } });
      }
    }
    if (!response.ok) throw new Error(`an Azure token: ${response.status} ${response.statusText}`);
    const answer = (await response.json()) as { access_token?: string; expires_in?: string | number; expires_on?: string | number };
    if (!answer.access_token) throw new Error('an Azure token: the answer holds no access_token');
    let expires = Date.now() + 3600_000;
    if (answer.expires_in !== undefined && Number.isFinite(Number(answer.expires_in))) expires = Date.now() + Number(answer.expires_in) * 1000;
    else if (answer.expires_on !== undefined && Number.isFinite(Number(answer.expires_on))) expires = Number(answer.expires_on) * 1000;
    return { token: answer.access_token, expires };
  };
  let pending: Promise<{ token: string; expires: number }> | undefined;
  return {
    kind: 'token',
    async token() {
      const fixed = getenv('AZURE_STORAGE_TOKEN');
      if (fixed !== '') return fixed;
      if (cached && cached.expires - Date.now() > 5 * 60 * 1000) return cached.token;
      pending ??= fetchToken()
        .then(token => (cached = token))
        .finally(() => {
          pending = undefined;
        });
      return (await pending).token;
    },
  };
}

/** What openAzureBucket takes beside the connection. */
export interface OpenAzureBucketOptions {
  /** The environment the credentials are read from; process.env by default. */
  readonly env?: StackEnvLike;
  readonly fetch?: FetchLike;
  /** The clock requests and URLs are signed with. */
  readonly now?: () => Date;
}

/**
 * Opens the container an azure connection names: at its endpoint, such as
 * Azurite's http://127.0.0.1:10000/devstoreaccount1, or at
 * https://<account>.blob.core.windows.net. Opening makes no request; the
 * first operation does.
 */
export function openAzureBucket(connection: BucketConnection, options: OpenAzureBucketOptions = {}): Bucket {
  const account = connection.account;
  if (!account) throw new Error(`bucket ${connection.name}: open on azure: the connection names no storage account`);
  const env = options.env ?? (globalThis as { process?: { env?: StackEnvLike } }).process?.env ?? {};
  const fetcher = options.fetch ?? fetch;
  const endpoint = new URL((connection.endpoint ?? `https://${account}.blob.core.windows.net`).replace(/\/+$/u, ''));
  return new AzureBucket(connection.name, account, endpoint, azureAuthOf(env, fetcher), fetcher, options.now ?? (() => new Date()));
}

/** A SAS's times, 2006-01-02T15:04:05Z. */
function sasTime(date: Date): string {
  return date.toISOString().replace(/\.\d{3}Z$/u, 'Z');
}

class AzureBucket implements Bucket {
  constructor(
    readonly name: string,
    private readonly account: string,
    private readonly endpoint: URL,
    private readonly auth: AzureAuth,
    private readonly fetcher: FetchLike,
    private readonly now: () => Date
  ) {}

  #blob(name: string): string {
    checkObjectName(name);
    checkSegments(name, 'azure');
    return name;
  }

  /** The URL of the blob, the container for an empty blob, or the service for no container. */
  url(container: string, blob: string, query: Record<string, string> = {}): URL {
    const url = new URL(this.endpoint.href);
    let path = `${url.pathname.replace(/\/+$/u, '')}/`;
    if (container !== '') path += blob !== '' ? `${container}/${blob}` : container;
    url.pathname = s3Escape(path, true);
    url.search = new URLSearchParams(query).toString();
    return url;
  }

  /** The Shared Key signature of a request. */
  #sharedKey(key: Buffer, method: string, url: URL, headers: Record<string, string>, length: number): string {
    const get = (name: string): string => headers[name.toLowerCase()] ?? '';
    const ms = Object.keys(headers)
      .filter(name => name.startsWith('x-ms-'))
      .sort();
    const fields = [
      method,
      get('Content-Encoding'),
      get('Content-Language'),
      length > 0 ? String(length) : '',
      get('Content-MD5'),
      get('Content-Type'),
      get('Date'),
      get('If-Modified-Since'),
      get('If-Match'),
      get('If-None-Match'),
      get('If-Unmodified-Since'),
      get('Range'),
    ];
    let toSign = fields.map(field => `${field}\n`).join('') + ms.map(name => `${name}:${headers[name]!.trim()}\n`).join('');
    toSign += `/${this.account}${url.pathname}`;
    const query = new Map<string, string[]>();
    for (const [name, value] of url.searchParams) query.set(name.toLowerCase(), [...(query.get(name.toLowerCase()) ?? []), value]);
    for (const name of [...query.keys()].sort()) toSign += `\n${name}:${query.get(name)!.sort().join(',')}`;
    return createHmac('sha256', key).update(toSign).digest('base64');
  }

  async #send(method: string, url: URL, extra: Record<string, string> = {}, body?: Uint8Array): Promise<Response> {
    const headers: Record<string, string> = { ...extra, 'x-ms-date': new Date(this.now()).toUTCString(), 'x-ms-version': VERSION };
    const auth = this.auth;
    if (auth.kind === 'key') {
      headers.authorization = `SharedKey ${this.account}:${this.#sharedKey(auth.key, method, url, headers, body?.byteLength ?? 0)}`;
    } else if (auth.kind === 'sas') {
      for (const [name, value] of auth.sas) url.searchParams.set(name, value);
    } else {
      headers.authorization = `Bearer ${await auth.token()}`;
    }
    return this.fetcher(url.href, { method, headers, ...(body ? { body: body as Uint8Array<ArrayBuffer> } : {}) });
  }

  async put(name: string, body: BucketBody, options: PutOptions = {}): Promise<PutResult> {
    const blob = this.#blob(name);
    const contentType = options.contentType;
    if (contentType !== undefined && CONTROL.test(contentType)) throw new Error(`content type ${JSON.stringify(contentType)} holds a control character`);
    const bytes = await bodyBytes(body);
    const headers: Record<string, string> = { 'x-ms-blob-type': 'BlockBlob' };
    if (contentType) headers['x-ms-blob-content-type'] = contentType;
    if (options.ifAbsent) headers['if-none-match'] = '*';
    const response = await this.#send('PUT', this.url(this.name, blob), headers, bytes);
    if (response.ok) {
      await response.body?.cancel();
      return { name, size: bytes.byteLength, ...(contentType ? { contentType } : {}), created: true };
    }
    if (options.ifAbsent && (response.status === 409 || response.status === 412)) {
      await response.body?.cancel();
      const held = await this.head(name);
      if (held === undefined) throw new Error(`bucket ${this.name}: object ${JSON.stringify(name)} was there when put looked and gone when it read it; put it again`);
      return { ...held, created: false };
    }
    throw await failure(this.name, `put ${name}`, response);
  }

  async head(name: string): Promise<BucketObject | undefined> {
    const response = await this.#send('HEAD', this.url(this.name, this.#blob(name)));
    await response.body?.cancel();
    if (response.status === 404) return undefined;
    if (!response.ok) throw await failure(this.name, `head ${name}`, response);
    return httpObject(name, response.headers);
  }

  async get(name: string): Promise<BucketRead> {
    const response = await this.#send('GET', this.url(this.name, this.#blob(name)));
    if (response.status === 404) {
      await response.body?.cancel();
      throw new ObjectNotFoundError(this.name, name);
    }
    if (!response.ok || !response.body) throw await failure(this.name, `get ${name}`, response);
    return { object: httpObject(name, response.headers), body: response.body };
  }

  async delete(name: string): Promise<void> {
    const response = await this.#send('DELETE', this.url(this.name, this.#blob(name)));
    if (response.status === 404) {
      await response.body?.cancel();
      throw new ObjectNotFoundError(this.name, name);
    }
    if (!response.ok) throw await failure(this.name, `delete ${name}`, response);
    await response.body?.cancel();
  }

  async list(options: ListOptions = {}): Promise<ListPage> {
    const pageSize = options.pageSize ?? DEFAULT_PAGE_SIZE;
    if (!Number.isInteger(pageSize) || pageSize <= 0) throw new Error(`a page holds ${pageSize} objects; want a whole number above 0`);
    const query: Record<string, string> = { restype: 'container', comp: 'list', maxresults: String(pageSize) };
    if (options.prefix) query.prefix = options.prefix;
    if (options.pageToken) query.marker = options.pageToken;
    const response = await this.#send('GET', this.url(this.name, '', query));
    if (!response.ok) throw await failure(this.name, `list ${JSON.stringify(options.prefix ?? '')}`, response);
    const xml = await response.text();
    const objects: BucketObject[] = xmlEntries(xml, 'Blob').map(entry => {
      const contentType = xmlText(entry, 'Content-Type');
      const modified = xmlText(entry, 'Last-Modified');
      return {
        name: xmlText(entry, 'Name') ?? '',
        size: Number(xmlText(entry, 'Content-Length') ?? 0),
        ...(contentType ? { contentType } : {}),
        ...(modified ? { updated: new Date(modified) } : {}),
      };
    });
    const marker = xmlText(xml, 'NextMarker');
    return { objects, ...(marker ? { nextPageToken: marker } : {}) };
  }

  async signedUrl(name: string, options: SignedUrlOptions): Promise<string> {
    const blob = this.#blob(name);
    checkSignedUrlOptions(options);
    const operation = `sign a ${options.method} URL for ${name}`;
    if (options.contentType !== undefined) {
      throw new Error(
        `bucket ${this.name}: ${operation}: a shared access signature on Azure binds no Content-Type, so it cannot make an upload send one; sign the PUT URL without a content type`
      );
    }
    const permissions = options.method === 'PUT' ? 'cw' : 'r';
    const now = this.now();
    const expiry = sasTime(new Date(now.getTime() + options.expiresInSeconds * 1000));
    const resource = `/blob/${this.account}/${this.name}/${blob}`;
    const query: Record<string, string> = { sv: VERSION, sr: 'b', sp: permissions, se: expiry };
    const auth = this.auth;
    let key: Buffer;
    let toSign: string;
    if (auth.kind === 'key') {
      key = auth.key;
      // The fields of a service SAS, version 2020-12-06 and later.
      toSign = [permissions, '', expiry, resource, '', '', '', VERSION, 'b', '', '', '', '', '', '', ''].join('\n');
    } else if (auth.kind === 'sas') {
      throw new Error(`bucket ${this.name}: ${operation}: a container reached with a shared access signature signs no URL; give the workload the account key or an identity`);
    } else {
      const start = sasTime(new Date(now.getTime() - 60_000));
      const end = sasTime(new Date(now.getTime() + options.expiresInSeconds * 1000 + 60_000));
      const response = await this.#send(
        'POST',
        this.url('', '', { restype: 'service', comp: 'userdelegationkey' }),
        { 'content-type': 'application/xml' },
        new TextEncoder().encode(`<?xml version="1.0" encoding="utf-8"?><KeyInfo><Start>${start}</Start><Expiry>${end}</Expiry></KeyInfo>`)
      );
      if (!response.ok) throw await failure(this.name, `${operation}: a user delegation key`, response);
      const xml = await response.text();
      const field = (tag: string): string => xmlText(xml, tag) ?? '';
      const delegation = {
        skoid: field('SignedOid'),
        sktid: field('SignedTid'),
        skt: field('SignedStart'),
        ske: field('SignedExpiry'),
        sks: field('SignedService'),
        skv: field('SignedVersion'),
      };
      Object.assign(query, delegation);
      key = Buffer.from(field('Value'), 'base64');
      // The fields of a user delegation SAS, version 2020-12-06 and later.
      toSign = [
        permissions,
        '',
        expiry,
        resource,
        delegation.skoid,
        delegation.sktid,
        delegation.skt,
        delegation.ske,
        delegation.sks,
        delegation.skv,
        '',
        '',
        '',
        '',
        '',
        VERSION,
        'b',
        '',
        '',
        '',
        '',
        '',
        '',
        '',
      ].join('\n');
    }
    query.sig = createHmac('sha256', key).update(toSign).digest('base64');
    return this.url(this.name, blob, query).href;
  }
}
