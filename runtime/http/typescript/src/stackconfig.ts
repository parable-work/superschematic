import {
  googleIdTokenSource,
  signedTokenSource,
  tokenFileSource,
  type Ed25519PrivateJwk,
  type GoogleIdTokenSourceOptions,
  type ServiceTokenSource,
  type SignedTokenSourceOptions,
  type TokenFileSourceOptions,
} from './credentials.js';
import {
  ed25519PublicJwkFromPem,
  isPem,
  type PublicJwk,
  type ServiceAuthAlgorithm,
  type ServiceAuthConfig,
  type ServiceAuthIssuer,
  type ServiceCallerConfig,
} from './serviceauth.js';

/*
The config fields an API's edges derive in a stack (section 3.4 of
docs/stack-model.md), the twin of the Go runtime's stackconfig package: a
database connection for the API's database, a service endpoint for each API
it calls, a bucket connection for each bucket it lists (D54), and for an API
with a service clause its callers field, what its server verifies a service
credential against. The generated config loader (the API package's
loadEnvConfig) and entrypoint read each from the environment variables a
platform sets, one per member of the value the edges' connectors derived:
the field's name, an underscore and the member's path in upper snake case
(SHOP_DB_DATABASE_URL, SHOP_API_SERVICE_CREDENTIAL_SOURCE,
SHOP_MEDIA_BUCKET_NAME, SHOP_API_CALLERS_ISSUERS_0_AUDIENCE). The members
are those of ir.DatabaseConnection, ir.ServiceEndpoint, ir.BucketConnection
and ir.ServiceAuth.

Each reader refuses what Go's refuses, with the same messages: the vectors
in runtime/http/testdata/stackconfig_parity.json hold the three runtimes to
one encoding (D51). Like the service auth verifier, nothing here imports
from node:, so it runs on Node.js, Bun and Workers.

The members a Worker alone reads (D64) are read here, and refused by the Go
and Rust readers: a database's D1 binding (field_D1_BINDING,
field_D1_DATABASE) and Hyperdrive binding (field_HYPERDRIVE_BINDING,
field_HYPERDRIVE_CONFIG, D92), a service's binding (field_BINDING_NAME,
field_BINDING_WORKER), and a bucket's R2 binding and credential
(field_BINDING, field_R2_ACCOUNT, field_R2_ACCESS_KEY_ID, field_R2_TOKEN).
The Workers entry (./workers) takes each binding from its env by the name
these give.
*/

/** An environment map: process.env, or a record a test builds. */
export type StackEnv = Readonly<Record<string, string | undefined>>;

/** A Cloud SQL connector configuration, which connects with IAM database authentication. */
export interface CloudSqlConnection {
  /** The instance connection name, project:region:instance. */
  readonly instance: string;
  /** The database's name on the instance. */
  readonly database: string;
  /** The IAM database user. */
  readonly user: string;
}

/**
 * A D1 database bound to a Worker (D64): the Workers entry takes the D1
 * binding named binding from its env, a SqlDatabase (./d1).
 */
export interface D1Connection {
  /** The name of the Worker's d1 binding. */
  readonly binding: string;
  /** The D1 database's uuid. */
  readonly database: string;
}

/**
 * A Postgres database bound to a Worker through a Hyperdrive config (D92):
 * the Workers entry takes the hyperdrive binding named binding from its env,
 * whose connection string reaches the database through Hyperdrive's pool
 * (./hyperdrive).
 */
export interface HyperdriveConnection {
  /** The name of the Worker's hyperdrive binding. */
  readonly binding: string;
  /** The Hyperdrive config's id. */
  readonly config: string;
}

/** A database connection a server opens a pool over: a connection string, or a Cloud SQL connector configuration. */
export type Database = { readonly url: string } | { readonly cloudSql: CloudSqlConnection };

/**
 * Any database connection loadDatabase reads: a Database, or a D1 binding
 * (D64) or a Hyperdrive binding (D92), which only a Worker reads.
 */
export type DatabaseConnection = Database | { readonly d1: D1Connection } | { readonly hyperdrive: HyperdriveConnection };

/** The credential sources the HTTP runtimes ship (D37). */
export const CREDENTIAL_SOURCES = ['google-id-token', 'token-file', 'signed-token'] as const;

/** One of CREDENTIAL_SOURCES. */
export type ServiceCredentialSource = (typeof CREDENTIAL_SOURCES)[number];

/** The header a callee reads the service credential from, and the one a credential with no headers travels in. */
export const SERVICE_AUTHORIZATION_HEADER = 'Service-Authorization';

/**
 * The source of a service credential and the headers that carry it, with
 * the members its source reads. Without headers it travels in
 * Service-Authorization alone.
 */
export type ServiceCredential =
  | {
      /** A Google ID token for audience, from the metadata server. */
      readonly source: 'google-id-token';
      readonly audience: string;
      readonly headers?: readonly string[];
    }
  | {
      /** A token read from tokenFile. */
      readonly source: 'token-file';
      readonly tokenFile: string;
      readonly headers?: readonly string[];
    }
  | {
      /** A token signed with key, a private JWK's JSON, as issuer for audience. */
      readonly source: 'signed-token';
      readonly audience: string;
      readonly issuer: string;
      readonly key: string;
      readonly headers?: readonly string[];
    };

/**
 * A Workers service binding to the callee's Worker (D64): the caller's
 * client sends each request through the binding named name, whose fetch
 * reaches the Worker however url names it.
 */
export interface ServiceBinding {
  /** The name of the caller's service binding. */
  readonly name: string;
  /** The callee's Worker. */
  readonly worker: string;
}

/** A service endpoint: how the server reaches an API it calls. */
export interface Service {
  /** The callee's base URL. */
  readonly url: string;
  /** The service binding a Worker calls the callee through; absent off Workers. */
  readonly binding?: ServiceBinding;
  /** The source of the service credential the client sends; absent for none. */
  readonly credential?: ServiceCredential;
}

/**
 * A per-edge account token scoped to one R2 bucket's objects (D64), with
 * which a Worker presigns S3 URLs for them (./r2).
 */
export interface R2Credential {
  /** The Cloudflare account's id. */
  readonly account: string;
  /**
   * The bucket's jurisdiction, eu or fedramp, whose buckets R2's S3 API
   * serves at <account>.<jurisdiction>.r2.cloudflarestorage.com; absent is
   * the default jurisdiction, at <account>.r2.cloudflarestorage.com.
   */
  readonly jurisdiction?: string;
  /** The token's id: R2's S3 access key. */
  readonly accessKeyId: string;
  /** The token's value, a secret: the hex SHA-256 of it is R2's S3 secret key. */
  readonly token: string;
}

/** Where a bucket's objects are (#1088): GCS, S3 or a store that speaks its API, Azure Blob Storage, or a directory on the host. */
export type BucketProvider = 'gcs' | 's3' | 'azure' | 'local';

/**
 * A bucket connection: how the server reaches a bucket an API it serves
 * lists in its buckets (D54), on the provider it names (#1088). Off Workers
 * it holds no credential: on gcp the workload's own account reaches the
 * bucket, on AWS and Azure the identity their default credential chains
 * find, and an emulator checks none. On Workers it names the R2 binding
 * that reaches the bucket and the credential that signs its URLs (D64).
 */
export interface BucketConnection {
  /** The bucket's name with its provider: an Azure container's on azure, and on local the directory's when field_NAME names none. */
  readonly name: string;
  /** The base URL of an emulator that serves the provider's API in its place, such as the local target's fake-gcs-server, or of an S3-compatible store, without a trailing slash; absent reaches the provider itself. */
  readonly endpoint?: string;
  /** Where the bucket's objects are; absent is gcs. */
  readonly provider?: Exclude<BucketProvider, 'gcs'>;
  /** The segments every object name begins with, ending with a slash, which the bucket adds to each name it is given and strips from each it answers; absent for the whole bucket. */
  readonly prefix?: string;
  /** On s3, the bucket's region; absent takes AWS_REGION or AWS_DEFAULT_REGION, or us-east-1. */
  readonly region?: string;
  /** On s3, whether the bucket is a path of the endpoint's URL (true) or its host (false); absent is a path. */
  readonly pathStyle?: boolean;
  /** On azure, the storage account. */
  readonly account?: string;
  /** On local, the absolute path of the directory that holds the objects. */
  readonly root?: string;
  /** The name of a Worker's r2_bucket binding to the bucket; absent off Workers. */
  readonly binding?: string;
  /** The credential that signs URLs for the bucket's objects on Workers. */
  readonly r2?: R2Credential;
}

/**
 * A Cloudflare Workers Durable Object namespace binding backing a MemoryStore
 * (D75, #652). Worker-only.
 */
export interface DurableObjectMemoryStore {
  /** The Worker's durable_object_namespace binding name. */
  readonly binding: string;
  /** The Durable Object class name (MemoryStoreObject). */
  readonly className: string;
  /** The Worker script hosting the Durable Object class. */
  readonly scriptName: string;
}

/** A Redis/Valkey memory store connection (D75). */
export interface RedisMemoryStoreConnection {
  /** The MemoryStore service's name, the first segment of every name the store holds for it. */
  readonly store: string;
  /** The server's redis:// or rediss:// URL. */
  readonly url: string;
  /** How the client authenticates: iam, the workload's access token as the password of user default, which needs rediss; or none. */
  readonly auth: MemoryStoreAuth;
  /** The PEM of the CA a rediss server is verified against; absent verifies it against the system's roots. */
  readonly ca?: string;
  /** The member's name in a member of a parameterized environment, which prefixes the store's names `<store>@<member>`. */
  readonly member?: string;
}

/** A Cloudflare Workers Durable Object memory store connection (D75, #652). */
export interface DurableObjectMemoryStoreConnection {
  /** The MemoryStore service's name, the first segment of every name the store holds for it. */
  readonly store: string;
  /** The Durable Object namespace binding that backs the store on Workers. */
  readonly durableObject: DurableObjectMemoryStore;
  /** The member's name in a member of a parameterized environment, which prefixes the store's names `<store>@<member>`. */
  readonly member?: string;
}

/**
 * A memory store connection: how the server, a job or a worker reaches a
 * memory store an API it serves uses (D75, #652) — either Redis/Valkey or a
 * Cloudflare Durable Object namespace binding on Workers. loadMemoryStore
 * returns null for a field none of whose variables is set, a disabled store.
 */
export type MemoryStoreConnection = RedisMemoryStoreConnection | DurableObjectMemoryStoreConnection;

/** The authentications of a memory store connection. */
export const MEMORY_STORE_AUTHS = ['iam', 'none'] as const;

/** iam or none. */
export type MemoryStoreAuth = (typeof MEMORY_STORE_AUTHS)[number];

/** What an API's callers field adds to the API's name in upper snake case: SHOP_API_CALLERS is shop-api's. */
export const CALLERS_SUFFIX = '_CALLERS';

/**
 * Thrown by the readers: every refused variable, one message each, which
 * names the variable and never carries a value the platform may have set
 * from a secret store. The message joins them with newlines, as Go's
 * errors.Join does.
 */
export class StackConfigError extends Error {
  readonly problems: readonly string[];

  constructor(problems: readonly string[]) {
    super(problems.join('\n'));
    this.name = 'StackConfigError';
    this.problems = problems;
  }
}

/** A list's length variable is at most this, so a mistaken value cannot make the loader read an unbounded number of variables. */
const MAX_COUNT = 1000;

const WHOLE_NUMBER = /^[+-]?[0-9]+$/u;

function processEnv(): StackEnv {
  return (globalThis as { process?: { env?: StackEnv } }).process?.env ?? {};
}

/** Go's %q for the values these messages quote. */
function quote(value: string): string {
  return JSON.stringify(value);
}

/** A variable's value, with an unset one and an empty one alike empty, as Go's os.Getenv reads them. */
function getenv(env: StackEnv, name: string): string {
  return env[name] ?? '';
}

/** The values of the variables named, and which of them are set and which are not. */
function partition(env: StackEnv, names: readonly string[]): { values: string[]; set: string[]; unset: string[] } {
  const values = names.map(name => getenv(env, name));
  return { values, set: names.filter((_, i) => values[i] !== ''), unset: names.filter((_, i) => values[i] === '') };
}

/**
 * Reads the database field named field: field_URL, the three
 * field_CLOUD_SQL_ variables, or on Workers the two field_D1_ variables
 * (D64) or the two field_HYPERDRIVE_ variables (D92). Throws
 * StackConfigError when none is set, two are, or only some of the Cloud
 * SQL, D1 or Hyperdrive variables.
 */
export function loadDatabase(field: string, env: StackEnv = processEnv()): DatabaseConnection {
  const url = getenv(env, `${field}_URL`);
  const cloud = [`${field}_CLOUD_SQL_INSTANCE`, `${field}_CLOUD_SQL_DATABASE`, `${field}_CLOUD_SQL_USER`];
  const { values, set, unset } = partition(env, cloud);
  const d1 = partition(env, [`${field}_D1_BINDING`, `${field}_D1_DATABASE`]);
  const hyperdrive = partition(env, [`${field}_HYPERDRIVE_BINDING`, `${field}_HYPERDRIVE_CONFIG`]);
  // A binding a Worker reads is the database's one form: each is refused
  // beside any other, then one with only some of its variables.
  for (const [bound, what] of [
    [d1, 'a D1 binding'],
    [hyperdrive, 'a Hyperdrive binding'],
  ] as const) {
    if (bound.set.length === 0) continue;
    const others = [...(url !== '' ? [`${field}_URL`] : []), ...set, ...(bound === hyperdrive ? d1.set : hyperdrive.set)];
    if (others.length > 0) {
      throw new StackConfigError([
        `environment variables ${bound.set.join(', ')} are set beside ${others.join(', ')}; a database connection is one of a connection string, a Cloud SQL connector configuration, a D1 binding and a Hyperdrive binding`,
      ]);
    }
    if (bound.unset.length > 0) {
      throw new StackConfigError([`environment variables ${bound.set.join(', ')} are set and ${bound.unset.join(', ')} is not; ${what} sets both`]);
    }
  }
  if (d1.set.length > 0) {
    const [binding, database] = d1.values as [string, string];
    return { d1: { binding, database } };
  }
  if (hyperdrive.set.length > 0) {
    const [binding, config] = hyperdrive.values as [string, string];
    return { hyperdrive: { binding, config } };
  }
  if (url !== '' && set.length > 0) {
    throw new StackConfigError([
      `environment variables ${field}_URL and ${set.join(', ')} are both set; a database connection is a connection string or a Cloud SQL connector configuration, not both`,
    ]);
  }
  if (url !== '') return { url };
  if (set.length === 0) {
    throw new StackConfigError([`required environment variable ${field}_URL, or ${cloud.join(', ')}, is not set`]);
  }
  if (unset.length > 0) {
    throw new StackConfigError([
      `environment variables ${set.join(', ')} are set and ${unset.join(', ')} is not; a Cloud SQL connection sets all three`,
    ]);
  }
  const [instance, database, user] = values as [string, string, string];
  return { cloudSql: { instance, database, user } };
}

/** The shape of a bucket's endpoint: an http or https URL with a host. */
const ENDPOINT = /^https?:\/\/[^/?#]+/u;
/** The shape of an R2 jurisdiction: one DNS label of lowercase letters and digits, which the S3 host holds. */
const JURISDICTION = /^[a-z0-9]+$/u;

/** The members a connection on each provider reads beside PROVIDER, PREFIX and URL, and whether each is required (#1088). */
const BUCKET_READS: Readonly<Record<BucketProvider, Readonly<Record<string, boolean>>>> = {
  gcs: { NAME: true, ENDPOINT: false },
  s3: { NAME: true, ENDPOINT: false, REGION: false, PATH_STYLE: false },
  azure: { NAME: true, ACCOUNT: true, ENDPOINT: false },
  local: { ROOT: true, NAME: false },
};

/** The members a provider may read, in the order the checks name them. */
const BUCKET_MEMBERS = ['NAME', 'ENDPOINT', 'REGION', 'PATH_STYLE', 'ACCOUNT', 'ROOT'] as const;

/** The members field_URL stands in for. */
const BUCKET_URL_MEMBERS = ['PROVIDER', 'NAME', 'PREFIX', 'ROOT'] as const;

/** The members a Worker's R2 binding reads none of. */
const BUCKET_OFF_WORKERS = ['PROVIDER', 'PREFIX', 'REGION', 'PATH_STYLE', 'ACCOUNT', 'ROOT', 'URL'] as const;

/** A control character: Unicode's Cc, as Go's unicode.IsControl and Rust's char::is_control read it. */
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/u;

/** What a field_URL names: gs://<bucket>[/<prefix>], s3://<bucket>[/<prefix>], az://<container>[/<prefix>] or file:///<directory>. */
function parseBucketUrl(url: string): { provider: BucketProvider; location: string; prefix: string } | undefined {
  if (url.startsWith('file://')) {
    const path = url.slice('file://'.length);
    if (!path.startsWith('/') || CONTROL.test(path)) return undefined;
    return { provider: 'local', location: path, prefix: '' };
  }
  for (const [scheme, provider] of [
    ['gs://', 'gcs'],
    ['s3://', 's3'],
    ['az://', 'azure'],
  ] as const) {
    if (!url.startsWith(scheme)) continue;
    const rest = url.slice(scheme.length);
    const slash = rest.indexOf('/');
    const name = slash < 0 ? rest : rest.slice(0, slash);
    const prefix = slash < 0 ? '' : rest.slice(slash + 1);
    if (name === '' || /[?#@:]/u.test(name) || CONTROL.test(name)) return undefined;
    return { provider, location: name, prefix };
  }
  return undefined;
}

/** A prefix as a connection holds it: '' for none, its segments with a slash after the last, or undefined for one that is no slash-separated segments. */
function normalizeBucketPrefix(prefix: string): string | undefined {
  if (prefix === '') return '';
  const trimmed = prefix.endsWith('/') ? prefix.slice(0, -1) : prefix;
  if (trimmed === '' || prefix.includes('\\') || CONTROL.test(prefix)) return undefined;
  if (trimmed.split('/').some(segment => segment === '' || segment === '.' || segment === '..')) return undefined;
  return `${trimmed}/`;
}

/**
 * Reads the bucket field named field (D54, #1088): field_PROVIDER, gcs
 * when it is unset, and the members the provider reads: field_NAME,
 * field_ENDPOINT, field_PREFIX, field_REGION and field_PATH_STYLE on s3,
 * field_ACCOUNT on azure, field_ROOT on local, or field_URL in place of
 * the provider, the name, the prefix and the root, as the Go and Rust
 * runtimes read them; and on Workers field_BINDING and the three
 * field_R2_ variables of its credential, with field_R2_JURISDICTION for a
 * bucket in a jurisdiction (D64). Throws StackConfigError for a required
 * member that is not set, a member the provider does not read, an endpoint
 * that is no http or https URL, a prefix that is no slash-separated
 * segments, a region, a path style, an account or a root that is no such
 * thing, a field_URL beside a member it stands in for; and for a binding
 * beside an endpoint or a member off Workers, for only some of the R2
 * variables, and for an R2 credential without a binding.
 */
export function loadBucket(field: string, env: StackEnv = processEnv()): BucketConnection {
  const get = (member: string): string => getenv(env, `${field}_${member}`);
  const values: Record<string, string> = Object.fromEntries(BUCKET_MEMBERS.map(member => [member, get(member)]));
  let providerName = get('PROVIDER');
  let prefix = get('PREFIX');
  const problems: string[] = [];

  const url = get('URL');
  const fromUrl = url !== '';
  if (fromUrl) {
    for (const member of BUCKET_URL_MEMBERS) {
      if (get(member) !== '') {
        problems.push(`environment variable ${field}_${member} is set beside ${field}_URL, which stands in for it; set one or the other`);
      }
    }
    const parsed = parseBucketUrl(url);
    if (parsed === undefined) {
      problems.push(
        `environment variable ${field}_URL is ${quote(url)}; want gs://<bucket>[/<prefix>], s3://<bucket>[/<prefix>], az://<container>[/<prefix>] or file:///<directory>`
      );
      throw new StackConfigError(problems);
    }
    providerName = parsed.provider;
    prefix = parsed.prefix;
    values[parsed.provider === 'local' ? 'ROOT' : 'NAME'] = parsed.location;
  }

  if (providerName === '') providerName = 'gcs';
  if (!Object.hasOwn(BUCKET_READS, providerName)) {
    problems.push(`environment variable ${field}_PROVIDER is ${quote(providerName)}; want gcs, s3, azure or local`);
    throw new StackConfigError(problems);
  }
  const provider = providerName as BucketProvider;
  const reads = BUCKET_READS[provider];
  for (const member of BUCKET_MEMBERS) {
    const value = values[member]!;
    const read = Object.hasOwn(reads, member);
    if (read && reads[member] && value === '') {
      problems.push(
        member === 'NAME'
          ? `required environment variable ${field}_NAME is not set`
          : `required environment variable ${field}_${member} is not set: a bucket on ${provider} reads it`
      );
    } else if (!read && value !== '') {
      problems.push(`environment variable ${field}_${member} is set, which a bucket on ${provider} does not read`);
    }
  }
  const { NAME: name, ENDPOINT: endpoint, REGION: region, PATH_STYLE: pathStyle, ACCOUNT: account, ROOT: root } = values as Record<
    (typeof BUCKET_MEMBERS)[number],
    string
  >;
  if (endpoint !== '' && !ENDPOINT.test(endpoint)) {
    problems.push(`environment variable ${field}_ENDPOINT is ${quote(endpoint)}; want an http or https URL`);
  }
  if (region !== '' && !(region.length <= 64 && /^[A-Za-z0-9-]+$/u.test(region))) {
    problems.push(`environment variable ${field}_REGION is ${quote(region)}; want a region's name, such as us-east-1 or auto`);
  }
  if (pathStyle !== '' && pathStyle !== 'true' && pathStyle !== 'false') {
    problems.push(`environment variable ${field}_PATH_STYLE is ${quote(pathStyle)}; want true or false`);
  }
  if (account !== '' && !/^[a-z0-9]{3,24}$/u.test(account)) {
    problems.push(`environment variable ${field}_ACCOUNT is ${quote(account)}; want a storage account's name: 3 to 24 lowercase letters and digits`);
  }
  if (root !== '' && !root.startsWith('/')) {
    problems.push(`environment variable ${field}_ROOT is ${quote(root)}; want an absolute path`);
  }
  const normalized = normalizeBucketPrefix(prefix);
  if (normalized === undefined) {
    problems.push(
      `environment variable ${field}_${fromUrl ? "URL's prefix" : 'PREFIX'} is ${quote(prefix)}; want slash-separated segments, with no empty, . or .. segment, no leading slash, and no backslash or control character`
    );
  }

  // A Worker's R2 binding and its credential (D64).
  const binding = getenv(env, `${field}_BINDING`);
  const r2 = partition(env, [`${field}_R2_ACCOUNT`, `${field}_R2_ACCESS_KEY_ID`, `${field}_R2_TOKEN`]);
  const jurisdiction = getenv(env, `${field}_R2_JURISDICTION`);
  if (binding !== '' && endpoint !== '') {
    problems.push(
      `environment variables ${field}_BINDING and ${field}_ENDPOINT are both set; a Worker's binding reaches the bucket, or an emulator serves it, not both`
    );
  }
  if (binding !== '') {
    for (const member of BUCKET_OFF_WORKERS) {
      if (get(member) !== '') {
        problems.push(
          `environment variable ${field}_${member} is set beside ${field}_BINDING; a Worker's binding reaches the bucket on R2, which reads only its name and the R2 credential`
        );
      }
    }
  }
  if (r2.set.length > 0 && r2.unset.length > 0) {
    problems.push(`environment variables ${r2.set.join(', ')} are set and ${r2.unset.join(', ')} is not; an R2 credential sets all three`);
  } else if (r2.set.length > 0 && binding === '') {
    problems.push(
      `environment variables ${r2.set.join(', ')} are set and ${field}_BINDING is not; an R2 credential signs URLs for the bucket a Worker's binding reaches`
    );
  }
  if (jurisdiction !== '' && r2.set.length === 0) {
    problems.push(
      `environment variable ${field}_R2_JURISDICTION is set and ${r2.unset.join(', ')} are not; a jurisdiction names the S3 host of an R2 credential's signed URLs`
    );
  } else if (jurisdiction !== '' && !JURISDICTION.test(jurisdiction)) {
    problems.push(`environment variable ${field}_R2_JURISDICTION is ${quote(jurisdiction)}; want a jurisdiction of lowercase letters and digits, eu or fedramp`);
  }
  if (problems.length > 0) throw new StackConfigError(problems);
  const [r2Account, accessKeyId, token] = r2.values as [string, string, string];
  return {
    name: name !== '' ? name : root,
    ...(endpoint !== '' ? { endpoint: endpoint.replace(/\/+$/u, '') } : {}),
    ...(provider !== 'gcs' ? { provider } : {}),
    ...(normalized ? { prefix: normalized } : {}),
    ...(region !== '' ? { region } : {}),
    ...(pathStyle !== '' ? { pathStyle: pathStyle === 'true' } : {}),
    ...(account !== '' ? { account } : {}),
    ...(root !== '' ? { root } : {}),
    ...(binding !== '' ? { binding } : {}),
    ...(r2.set.length > 0 ? { r2: { account: r2Account, accessKeyId, token, ...(jurisdiction !== '' ? { jurisdiction } : {}) } } : {}),
  };
}

/** The shape of a memory store's URL: redis or rediss, a host, and no user or password. */
const MEMORY_STORE_URL = /^rediss?:\/\/[^/?#@\t\n\f\r ]+(\/[0-9]*)?$/u;

/** The bytes no segment of a memory store's names holds, besides the control bytes. */
const SEGMENT_REFUSED = new Set([...':*?[]@\\'].map(c => c.charCodeAt(0)));

/** Whether s is one segment of a memory store's names (D75): 1 to 128 bytes of UTF-8, none a control byte or one of : * ? [ ] @ \. */
function memoryStoreSegment(s: string): boolean {
  const bytes = new TextEncoder().encode(s);
  if (bytes.length === 0 || bytes.length > 128) return false;
  return bytes.every(b => b >= 0x20 && b !== 0x7f && !SEGMENT_REFUSED.has(b));
}

/**
 * Reads the memory store field named field: field_STORE, field_URL and
 * field_AUTH, and field_CA and field_MEMBER when set (D75). Returns null
 * when none of them is set: a disabled store. Throws StackConfigError for
 * a required variable that is not set, a store or a member that is no
 * segment, a URL that is no redis or rediss URL with a host and no user or
 * password, a CA with redis or one that holds no PEM certificate, and an
 * authentication other than iam and none, or iam with redis. No message
 * holds the URL or the CA.
 */
export function loadMemoryStore(field: string, env: StackEnv = processEnv()): MemoryStoreConnection | null {
  const store = getenv(env, `${field}_STORE`);
  const url = getenv(env, `${field}_URL`);
  const ca = getenv(env, `${field}_CA`);
  const auth = getenv(env, `${field}_AUTH`);
  const member = getenv(env, `${field}_MEMBER`);
  const doBinding = getenv(env, `${field}_DURABLE_OBJECT_BINDING`);
  const doClassName = getenv(env, `${field}_DURABLE_OBJECT_CLASS_NAME`);
  const doScriptName = getenv(env, `${field}_DURABLE_OBJECT_SCRIPT_NAME`);
  if (store === '' && url === '' && ca === '' && auth === '' && member === '' && doBinding === '' && doClassName === '' && doScriptName === '') {
    return null;
  }
  const problems: string[] = [];
  const segment = 'want one segment: 1 to 128 bytes, with no : * ? [ ] @ \\ or control character';
  if (doBinding !== '' || doClassName !== '' || doScriptName !== '') {
    if (url !== '' || ca !== '' || auth !== '') {
      problems.push(`environment variable ${field}_DURABLE_OBJECT_BINDING cannot be combined with URL, CA or AUTH`);
    }
    for (const [name, value] of [
      ['STORE', store],
      ['DURABLE_OBJECT_BINDING', doBinding],
      ['DURABLE_OBJECT_CLASS_NAME', doClassName],
      ['DURABLE_OBJECT_SCRIPT_NAME', doScriptName],
    ] as const) {
      if (value === '') {
        problems.push(
          `required environment variable ${field}_${name} is not set: a Durable Object memory store connection sets STORE, DURABLE_OBJECT_BINDING, DURABLE_OBJECT_CLASS_NAME and DURABLE_OBJECT_SCRIPT_NAME`
        );
      }
    }
    if (store !== '' && !memoryStoreSegment(store)) problems.push(`environment variable ${field}_STORE is ${quote(store)}; ${segment}`);
    if (member !== '' && !memoryStoreSegment(member)) problems.push(`environment variable ${field}_MEMBER is ${quote(member)}; ${segment}`);
    if (problems.length > 0) throw new StackConfigError(problems);
    return {
      store,
      durableObject: { binding: doBinding, className: doClassName, scriptName: doScriptName },
      ...(member !== '' ? { member } : {}),
    };
  }
  for (const [name, value] of [
    ['STORE', store],
    ['URL', url],
    ['AUTH', auth],
  ] as const) {
    if (value === '') {
      problems.push(
        `required environment variable ${field}_${name} is not set: a memory store connection sets STORE, URL and AUTH, or none of its variables for a disabled store`
      );
    }
  }
  if (store !== '' && !memoryStoreSegment(store)) problems.push(`environment variable ${field}_STORE is ${quote(store)}; ${segment}`);
  if (member !== '' && !memoryStoreSegment(member)) problems.push(`environment variable ${field}_MEMBER is ${quote(member)}; ${segment}`);
  if (url !== '' && !MEMORY_STORE_URL.test(url)) {
    problems.push(`environment variable ${field}_URL is no redis:// or rediss:// URL with a host and no user or password`);
  }
  const tls = url.startsWith('rediss://');
  if (ca !== '') {
    if (url.startsWith('redis://')) {
      problems.push(`environment variable ${field}_CA is set with a redis:// URL; a CA verifies a rediss:// server`);
    } else if (!ca.includes('-----BEGIN CERTIFICATE-----')) {
      problems.push(`environment variable ${field}_CA holds no PEM certificate`);
    }
  }
  if (auth === 'iam') {
    if (url !== '' && !tls) {
      problems.push(`environment variable ${field}_AUTH is iam with a redis:// URL; an access token travels only over rediss://`);
    }
  } else if (auth !== '' && auth !== 'none') {
    problems.push(`environment variable ${field}_AUTH is ${quote(auth)}; want iam or none`);
  }
  if (problems.length > 0) throw new StackConfigError(problems);
  return {
    store,
    url,
    auth: auth as MemoryStoreAuth,
    ...(ca !== '' ? { ca } : {}),
    ...(member !== '' ? { member } : {}),
  };
}

/** The credential members, in the order the messages name them. */
const CREDENTIAL_MEMBERS = ['AUDIENCE', 'TOKEN_FILE', 'ISSUER', 'KEY'] as const;

type CredentialMember = (typeof CREDENTIAL_MEMBERS)[number];

/** The members each source reads. */
const SOURCE_READS: Readonly<Record<ServiceCredentialSource, readonly CredentialMember[]>> = {
  'google-id-token': ['AUDIENCE'],
  'token-file': ['TOKEN_FILE'],
  'signed-token': ['AUDIENCE', 'ISSUER', 'KEY'],
};

/**
 * The variables of a signed-token credential's two rotating key slots
 * (docs/stack-model.md, section 9.2), under its field_CREDENTIAL_ prefix, in
 * the order they are read.
 */
const SLOT_MEMBERS = ['SLOTS_A_KEY', 'SLOTS_A_ROTATES', 'SLOTS_B_KEY', 'SLOTS_B_ROTATES'] as const;

type SlotMember = (typeof SLOT_MEMBERS)[number];

/** A key slot's rotation time: RFC 3339 in UTC and whole seconds, which compares as a string. */
const ROTATES_PATTERN = /^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$/;

function isSource(value: string): value is ServiceCredentialSource {
  return (CREDENTIAL_SOURCES as readonly string[]).includes(value);
}

/**
 * Reads the service field named field: field_URL, on Workers the two
 * field_BINDING_ variables of its service binding (D64), and the
 * field_CREDENTIAL_ variables when field_CREDENTIAL_SOURCE is set. Throws
 * StackConfigError without a URL, for only one of the binding's
 * variables, for a credential member set without a source, for an unknown
 * source, for a member the source reads that is unset or one it does not
 * read that is set, and for headers that lack Service-Authorization.
 *
 * A signed-token credential reads one key, field_CREDENTIAL_KEY, or an
 * edge's two rotating key slots (docs/stack-model.md, section 9.2), each a
 * key and the time it rotates: field_CREDENTIAL_SLOTS_A_KEY,
 * field_CREDENTIAL_SLOTS_A_ROTATES, and the same for B. The credential's
 * key is then the younger slot's key, the slot that rotates later, a's on a
 * tie. A time is RFC 3339 in UTC and whole seconds, 2027-06-03T12:00:00Z, as
 * the time provider's Rotating node writes it, so two compare as strings.
 */
export function loadService(field: string, env: StackEnv = processEnv()): Service {
  const url = getenv(env, `${field}_URL`);
  if (url === '') throw new StackConfigError([`required environment variable ${field}_URL is not set`]);
  const bound = partition(env, [`${field}_BINDING_NAME`, `${field}_BINDING_WORKER`]);
  if (bound.set.length > 0 && bound.unset.length > 0) {
    throw new StackConfigError([`environment variables ${bound.set.join(', ')} are set and ${bound.unset.join(', ')} is not; a service binding sets both`]);
  }
  const [bindingName, worker] = bound.values as [string, string];
  const binding = bound.set.length > 0 ? { binding: { name: bindingName, worker } } : {};
  const prefix = `${field}_CREDENTIAL_`;
  const members = Object.fromEntries(CREDENTIAL_MEMBERS.map(name => [name, getenv(env, prefix + name)])) as Record<CredentialMember, string>;
  const headers = getenv(env, `${prefix}HEADERS`);
  const slots = Object.fromEntries(SLOT_MEMBERS.map(name => [name, getenv(env, prefix + name)])) as Record<SlotMember, string>;
  const slotted = SLOT_MEMBERS.some(name => slots[name] !== '');
  const source = getenv(env, `${prefix}SOURCE`);
  if (source === '') {
    for (const name of [...CREDENTIAL_MEMBERS, ...SLOT_MEMBERS]) {
      const value = name in members ? members[name as CredentialMember] : slots[name as SlotMember];
      if (value !== '') {
        throw new StackConfigError([`environment variable ${prefix}${name} is set and ${prefix}SOURCE is not`]);
      }
    }
    if (headers !== '') {
      throw new StackConfigError([`environment variable ${prefix}HEADERS is set and ${prefix}SOURCE is not`]);
    }
    return { url, ...binding };
  }
  if (!isSource(source)) {
    throw new StackConfigError([
      `environment variable ${prefix}SOURCE is ${quote(source)}; want ${CREDENTIAL_SOURCES[0]}, ${CREDENTIAL_SOURCES[1]} or ${CREDENTIAL_SOURCES[2]}`,
    ]);
  }
  const problems: string[] = [];
  const reads = source === 'signed-token' && slotted ? SOURCE_READS[source].filter(name => name !== 'KEY') : SOURCE_READS[source];
  for (const name of CREDENTIAL_MEMBERS) {
    const needed = reads.includes(name);
    if (name === 'KEY' && slotted && members[name] !== '' && source === 'signed-token') {
      problems.push(`environment variable ${prefix}KEY is set beside ${prefix}SLOTS_; a signed-token credential reads one key or two slots`);
    } else if (needed && members[name] === '') {
      problems.push(`required environment variable ${prefix}${name} is not set: a ${source} credential reads it`);
    } else if (!needed && members[name] !== '') {
      problems.push(`environment variable ${prefix}${name} is set, which a ${source} credential does not read`);
    }
  }
  let key = members.KEY;
  if (slotted) {
    for (const name of SLOT_MEMBERS) {
      const value = slots[name];
      if (source !== 'signed-token') {
        if (value !== '') problems.push(`environment variable ${prefix}${name} is set, which a ${source} credential does not read`);
      } else if (value === '') {
        problems.push(`required environment variable ${prefix}${name} is not set: a signed-token credential with slots reads it`);
      } else if (name.endsWith('_ROTATES') && !ROTATES_PATTERN.test(value)) {
        problems.push(`environment variable ${prefix}${name} is ${quote(value)}; want an RFC 3339 time in UTC and whole seconds, such as 2027-06-03T12:00:00Z`);
      }
    }
    // The younger slot rotates later; on a tie, a's.
    key = slots.SLOTS_B_ROTATES > slots.SLOTS_A_ROTATES ? slots.SLOTS_B_KEY : slots.SLOTS_A_KEY;
  }
  let headerNames: string[] | undefined;
  if (headers !== '') {
    headerNames = [];
    let hasServiceHeader = false;
    for (const raw of headers.split(',')) {
      const header = raw.trim();
      if (header === '') {
        problems.push(`environment variable ${prefix}HEADERS has an empty header name`);
        continue;
      }
      hasServiceHeader ||= header.toLowerCase() === SERVICE_AUTHORIZATION_HEADER.toLowerCase();
      headerNames.push(header);
    }
    if (!hasServiceHeader) {
      problems.push(`environment variable ${prefix}HEADERS lacks ${SERVICE_AUTHORIZATION_HEADER}, the header the callee reads`);
    }
  }
  if (problems.length > 0) throw new StackConfigError(problems);
  const carried = headerNames ? { headers: headerNames } : {};
  let credential: ServiceCredential;
  switch (source) {
    case 'google-id-token':
      credential = { source, audience: members.AUDIENCE, ...carried };
      break;
    case 'token-file':
      credential = { source, tokenFile: members.TOKEN_FILE, ...carried };
      break;
    case 'signed-token':
      credential = { source, audience: members.AUDIENCE, issuer: members.ISSUER, key, ...carried };
      break;
  }
  return { url, ...binding, credential };
}

/** Reads a callers field's variables and records which it read. */
class CallerVars {
  readonly read = new Set<string>();
  readonly problems: string[] = [];

  constructor(readonly vars: ReadonlyMap<string, string>) {}

  get(name: string): string | undefined {
    this.read.add(name);
    return this.vars.get(name);
  }

  fail(message: string): void {
    this.problems.push(message);
  }

  /** A variable that must be set and not empty. */
  required(name: string): string {
    const value = this.get(name) ?? '';
    if (value === '') this.fail(`required environment variable ${name} is not set`);
    return value;
  }

  /**
   * The key whose variables begin with p: its JWK's JSON, or the PEM of an
   * Ed25519 public key's SubjectPublicKeyInfo, which the generic
   * connector's key node writes (D63) and which is read as an Ed25519 JWK
   * whose kid is its thumbprint. Exactly one is set.
   */
  key(p: string): PublicJwk | undefined {
    const jwkName = `${p}JWK`;
    const pemName = `${p}PEM`;
    const jwk = this.get(jwkName) ?? '';
    const pem = this.get(pemName) ?? '';
    if (jwk !== '' && pem !== '') {
      this.fail(`environment variables ${jwkName} and ${pemName} are both set; a key is a JWK or a PEM`);
    } else if (pem !== '') {
      try {
        return ed25519PublicJwkFromPem(pem);
      } catch (error) {
        this.fail(`environment variable ${pemName} is not an Ed25519 public key's PEM: ${(error as Error).message}`);
      }
    } else if (jwk !== '') {
      const key = parseJwk(jwk);
      if (typeof key !== 'string') return key;
      this.fail(`environment variable ${jwkName} is not a JWK: ${key}`);
    } else {
      this.fail(`required environment variable ${jwkName} or ${pemName} is not set`);
    }
    return undefined;
  }

  /** A list's length. */
  count(name: string, least: number): number {
    const value = this.required(name);
    if (value === '') return 0;
    const n = WHOLE_NUMBER.test(value) ? Number(value) : Number.NaN;
    if (!Number.isSafeInteger(n) || n < least || n > MAX_COUNT) {
      this.fail(`environment variable ${name} is ${quote(value)}; want a number of entries from ${least} to ${MAX_COUNT}`);
      return 0;
    }
    return n;
  }

  /** A comma-separated list, which must not be empty when set. */
  list(name: string, required: boolean): string[] | undefined {
    const value = this.get(name) ?? '';
    if (value === '') {
      if (required) this.fail(`required environment variable ${name} is not set`);
      return undefined;
    }
    const out: string[] = [];
    for (const raw of value.split(',')) {
      const item = raw.trim();
      if (item === '') {
        this.fail(`environment variable ${name} has an empty entry`);
        continue;
      }
      out.push(item);
    }
    return out;
  }

  /** The issuer whose variables begin with p. */
  issuer(p: string): ServiceAuthIssuer {
    const issuer = this.required(`${p}ISSUER`);
    const issuerAliases = this.list(`${p}ISSUER_ALIASES`, false);
    const audience = this.required(`${p}AUDIENCE`);
    const algorithms = (this.list(`${p}ALGORITHMS`, true) ?? []) as ServiceAuthAlgorithm[];
    const jwksUrl = this.get(`${p}JWKS_URL`);
    const jwksBearerTokenFile = this.get(`${p}JWKS_BEARER_TOKEN_FILE`);
    const jwksCaFile = this.get(`${p}JWKS_CA_FILE`);
    let keys: PublicJwk[] | undefined;
    if (this.get(`${p}KEYS`) !== undefined) {
      const n = this.count(`${p}KEYS`, 1);
      for (let j = 0; j < n; j++) {
        const key = this.key(`${p}KEYS_${j}_`);
        if (key) (keys ??= []).push(key);
      }
    }
    const subjectClaim = this.get(`${p}SUBJECT_CLAIM`);
    let maxLifetimeSeconds: number | undefined;
    const lifetime = this.get(`${p}MAX_LIFETIME_SECONDS`);
    if (lifetime !== undefined) {
      const n = WHOLE_NUMBER.test(lifetime) ? Number(lifetime) : Number.NaN;
      if (!Number.isSafeInteger(n) || n < 1) {
        this.fail(`environment variable ${p}MAX_LIFETIME_SECONDS is ${quote(lifetime)}; want a whole number of seconds above 0`);
      } else {
        maxLifetimeSeconds = n;
      }
    }
    const callers = new Map<string, ServiceCallerConfig>();
    const n = this.count(`${p}CALLERS`, 1);
    for (let k = 0; k < n; k++) {
      const q = `${p}CALLERS_${k}_`;
      const subject = this.required(`${q}SUBJECT`);
      const caller: ServiceCallerConfig = { deployable: this.required(`${q}DEPLOYABLE`), serves: this.list(`${q}SERVES`, true) ?? [] };
      if (callers.has(subject) && subject !== '') {
        this.fail(`environment variable ${q}SUBJECT is ${subject}, another caller's of the issuer ${issuer}`);
        continue;
      }
      callers.set(subject, caller);
    }
    // A member the environment leaves empty is absent, as the Go config's
    // zero value is: the verifier reads both alike.
    return {
      issuer,
      ...(issuerAliases ? { issuerAliases } : {}),
      audience,
      algorithms,
      ...(jwksUrl ? { jwksUrl } : {}),
      ...(jwksBearerTokenFile ? { jwksBearerTokenFile } : {}),
      ...(jwksCaFile ? { jwksCaFile } : {}),
      ...(keys ? { keys } : {}),
      ...(subjectClaim ? { subjectClaim } : {}),
      ...(maxLifetimeSeconds ? { maxLifetimeSeconds } : {}),
      callers: Object.fromEntries(callers),
    };
  }
}

/** A JWK's JSON parsed to an object, or the reason it is not one. */
function parseJwk(text: string): PublicJwk | string {
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch (err) {
    return err instanceof Error ? err.message : String(err);
  }
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return 'not a JSON object';
  return value as PublicJwk;
}

/**
 * Reads the callers field named field: what the server of an API with a
 * service clause verifies a caller's service credential against (sections
 * 3.4 and 9.2 of docs/stack-model.md). Its value is an ir.ServiceAuth, one
 * variable per member, a list of objects as a variable holding its length
 * and each object's members under its index:
 *
 *     field_ISSUERS                          the number of issuers
 *     field_ISSUERS_<i>_ISSUER               the iss the issuer writes
 *     field_ISSUERS_<i>_ISSUER_ALIASES       other iss values, comma-separated
 *     field_ISSUERS_<i>_AUDIENCE             the aud a token must hold
 *     field_ISSUERS_<i>_ALGORITHMS           RS256, ES256 or EdDSA, comma-separated
 *     field_ISSUERS_<i>_JWKS_URL             where the issuer's keys are, with
 *     field_ISSUERS_<i>_JWKS_BEARER_TOKEN_FILE  a file the fetch sends as its bearer, and
 *     field_ISSUERS_<i>_JWKS_CA_FILE            the CA bundle the fetch trusts, or
 *     field_ISSUERS_<i>_KEYS                 the number of keys, each
 *     field_ISSUERS_<i>_KEYS_<j>_JWK         a public JWK as JSON, or
 *     field_ISSUERS_<i>_KEYS_<j>_PEM         an Ed25519 public key's PEM (D63)
 *     field_ISSUERS_<i>_SUBJECT_CLAIM        the claim that names the caller
 *     field_ISSUERS_<i>_MAX_LIFETIME_SECONDS the longest a token may live
 *     field_ISSUERS_<i>_CALLERS              the number of callers, each
 *     field_ISSUERS_<i>_CALLERS_<k>_SUBJECT     the claim's value
 *     field_ISSUERS_<i>_CALLERS_<k>_DEPLOYABLE  the deployable it is
 *     field_ISSUERS_<i>_CALLERS_<k>_SERVES      the APIs it serves, comma-separated
 *
 * It returns the field as the ServiceAuthConfig serviceAuthenticator takes,
 * each issuer's callers keyed by subject. No issuers means no server calls
 * the API in the environment: the authenticator then refuses every service
 * credential. A variable under the field's name that is no member, or a
 * list whose length its variables do not match, is refused.
 */
export function loadCallers(field: string, env: StackEnv = processEnv()): ServiceAuthConfig {
  const vars = new Map<string, string>();
  for (const [name, value] of Object.entries(env)) {
    if (value !== undefined && name.startsWith(`${field}_`)) vars.set(name, value);
  }
  const c = new CallerVars(vars);
  const issuers: ServiceAuthIssuer[] = [];
  const n = c.count(`${field}_ISSUERS`, 0);
  for (let i = 0; i < n; i++) issuers.push(c.issuer(`${field}_ISSUERS_${i}_`));
  const unknown = [...vars.keys()].filter(name => !c.read.has(name)).sort();
  for (const name of unknown) c.fail(`environment variable ${name} is no member of the callers field ${field}`);
  if (c.problems.length > 0) throw new StackConfigError(c.problems);
  return { issuers };
}

/** What an SDK's `serviceCredential` takes: the token source, and the headers that carry the token. */
export interface ServiceCredentialConfig {
  readonly token: ServiceTokenSource;
  readonly headers: readonly string[];
}

/** Options the credential sources take, for tests. */
export interface ServiceCredentialOptions {
  readonly googleIdToken?: GoogleIdTokenSourceOptions;
  readonly tokenFile?: TokenFileSourceOptions;
  readonly signedToken?: SignedTokenSourceOptions;
}

/**
 * The SDK `serviceCredential` of a loaded credential, over the runtime's
 * sources (section 9.6 of docs/stack-model.md): a Google ID token for its
 * audience, the token in its file, or a token signed with its key as its
 * issuer, for its audience. The headers are the credential's, or
 * Service-Authorization alone. Undefined for no credential. Throws when a
 * signed-token key is neither an Ed25519 private JWK's JSON nor an Ed25519
 * private key's PKCS#8 PEM, which the generic connector gives (D63).
 */
export function serviceCredentialFor(credential: ServiceCredential, options?: ServiceCredentialOptions): ServiceCredentialConfig;
export function serviceCredentialFor(credential: ServiceCredential | undefined, options?: ServiceCredentialOptions): ServiceCredentialConfig | undefined;
export function serviceCredentialFor(credential: ServiceCredential | undefined, options: ServiceCredentialOptions = {}): ServiceCredentialConfig | undefined {
  if (!credential) return undefined;
  const headers = credential.headers && credential.headers.length > 0 ? credential.headers : [SERVICE_AUTHORIZATION_HEADER];
  switch (credential.source) {
    case 'google-id-token':
      return { token: googleIdTokenSource(credential.audience, options.googleIdToken), headers };
    case 'token-file':
      return { token: tokenFileSource(credential.tokenFile, options.tokenFile), headers };
    case 'signed-token': {
      const claims = { issuer: credential.issuer, subject: credential.issuer, audience: credential.audience };
      // The generic connector's key is a PKCS#8 PEM, the local target's a
      // JWK's JSON (D63).
      if (isPem(credential.key)) return { token: signedTokenSource(credential.key, claims, options.signedToken), headers };
      let key: unknown;
      try {
        key = JSON.parse(credential.key);
      } catch {
        throw new Error('serviceCredentialFor: the signed-token key is not a JWK or a PEM');
      }
      return { token: signedTokenSource(key as Ed25519PrivateJwk, claims, options.signedToken), headers };
    }
  }
  const source: never = credential;
  throw new Error(`service credential source ${quote((source as { source: string }).source)} is not one the runtime ships`);
}

/** What the name of an API's CORS field adds to the API's name in upper snake case: SHOP_API_CORS is shop-api's (D55). */
export const CORS_SUFFIX = '_CORS';

/** An origin a browser sends: an http or https URL with a host and nothing after it. */
const ORIGIN = /^https?:\/\/[^/?#@\s]+$/u;

/**
 * Reads the CORS field named field: the origins of the sites that call the
 * API (section 8.10 of docs/stack-model.md, D55), its one member
 * field_ORIGINS, a comma-separated list. An unset or empty field_ORIGINS is
 * no origin: no site calls the API in the environment, and its server
 * answers no CORS. Throws StackConfigError for an entry that is no origin
 * and for a variable under the field's name that is no member, as Go's
 * LoadCORS refuses them.
 */
export function loadCors(field: string, env: StackEnv = processEnv()): string[] {
  const problems: string[] = [];
  const origins: string[] = [];
  for (const [name, value] of Object.entries(env)) {
    if (value === undefined || !name.startsWith(`${field}_`)) continue;
    if (name !== `${field}_ORIGINS`) {
      problems.push(`environment variable ${name} is no member of the CORS field ${field}`);
      continue;
    }
    if (value === '') continue;
    for (const entry of value.split(',')) {
      const origin = entry.trim();
      if (origin === '') {
        problems.push(`environment variable ${name}: an entry is empty`);
      } else if (!ORIGIN.test(origin)) {
        problems.push(`environment variable ${name}: ${quote(origin)} is no origin: an origin is <scheme>://<host>[:<port>] and nothing more`);
      } else if (!origins.includes(origin)) {
        origins.push(origin);
      }
    }
  }
  if (problems.length > 0) throw new StackConfigError(problems.sort());
  return origins;
}
