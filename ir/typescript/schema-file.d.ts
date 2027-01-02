// @generated; do not edit
// TypeScript types for the schema-file data form: the JSON a *.schema.json
// file holds and `superschematic format --to=json` writes, either a
// multi-definition Document or one definition in its file form. They are
// written from the JSON Schema `superschematic json-schema` emits for the
// core registry (schema-file.json in this package), which is reflected from
// the Go IR structs. A registry closes seven parts of that schema, which
// these types leave open: the extensions slots, the documents, the schema
// kinds, the MCP invocation policy key, a behavior's name and config, and a
// bundle's name and settings.
// Regenerate with:
//   go run ./internal/tools/schemafiletypes

/** A schema kind: one of the core's, or one a registry adds. */
export type SchemaKind = 'API' | 'Bucket' | 'DB' | 'General' | 'MemoryStore' | 'Site' | 'Stack' | 'Tasks' | (string & {});

/**
 * Extension data, keyed by extension name. On a type, a field, an operation
 * or an operation set, an extension's object is keyed by its decorator
 * names, each holding the decorator's argument (true for a decorator that
 * takes none). On the document root the object is the extension's own. A
 * registry admits the extensions and decorators it links.
 */
export type Extensions = { [extension: string]: { [key: string]: unknown } };

/**
 * Sidecar documents, keyed by document name. A registry admits the
 * documents it registers, each with its own schema.
 */
export type Documents = { [document: string]: unknown };

/**
 * A Superschematic source file in the JSON or YAML projection: a
 * multi-definition document mirroring the Schema IR, or a single definition
 * object.
 */
export type SchemaFile = Document | TypeDef | EnumFile | UnionFile | ScalarFile | OperationSetFile;

export interface AccessGrantsDef {
}

export interface AccessGrantsOperationsConfig {
  permission?: string;
}

export interface AccessLogDef {
  chained?: boolean;
  retentionDays?: number;
  scopeField?: string;
  signingKeyEnv?: string;
}

export interface AgentsDef {
  part: string;
}

export interface App {
  callsApi?: boolean;
  comment?: string;
  extensions?: string[];
  http?: boolean;
  name: string;
  readiness?: string;
}

export interface ArgumentDef {
  comment?: string;
  default?: string;
  description?: string;
  encrypted?: boolean;
  isQuery?: boolean;
  name: string;
  references?: ReferenceDef;
  required?: boolean;
  search?: boolean;
  sort?: string[];
  typeRef: TypeRef;
  validateDimensions?: number;
  validateIn?: string[];
  validateListMax?: number;
  validateListMin?: number;
  validateMax?: number;
  validateMaxLength?: number;
  validateMin?: number;
  validateMinLength?: number;
  validatePattern?: string;
  validatePrecision?: number;
  validateScale?: number;
}

export interface AttachmentThumbnailDef {
  format: string;
  maxHeight: number;
  maxWidth: number;
  name: string;
}

export interface AttachmentsDef {
  derivatives?: AttachmentsDerivativesDef;
  maxFileBytes?: number;
  maxFiles?: number;
  maxRowBytes?: number;
  mediaTypes?: string[];
  released: string;
  sanitize?: AttachmentsSanitizeDef;
  verifyMagicBytes?: boolean;
}

export interface AttachmentsDerivativesDef {
  blurhash?: boolean;
  queue?: string;
  thumbnails?: AttachmentThumbnailDef[];
}

export interface AttachmentsSanitizeDef {
  canonicalizeMp4?: boolean;
  maxImagePixels?: number;
  rejectSvgScripts?: boolean;
  stripExif?: boolean;
}

export interface AudienceDef {
  agents?: string;
  default?: string;
  inheritFrom?: string;
  levels?: string[];
  links?: string;
  operationLevels?: { [key: string]: string };
  owner?: string;
  public?: boolean;
  queue?: string;
  sharePermission?: string;
}

export interface AuditChainDef {
  retentionDays?: number;
  scopeField?: string;
  signingKeyEnv?: string;
}

export interface BatchConfig {
  max?: number;
}

export interface BehaviorOperationMCP {
  hidden?: boolean;
  invocationPolicy?: string;
  reason?: string;
  writeInvocationPolicy?: string;
}

export interface BehaviorOperationsConfig {
  batch?: { [key: string]: BatchConfig };
  mcp?: BehaviorOperationsMCP;
  type: string;
}

export interface BehaviorOperationsMCP {
  behaviors?: { [key: string]: BehaviorOperationMCP };
  hidden?: boolean;
  invocationPolicy?: string;
  operations?: { [key: string]: BehaviorOperationMCP };
  reason?: string;
  writeInvocationPolicy?: string;
}

export interface BehaviorRef {
  /**
   * The type's config of the behavior, which the registry holds to the
   * behavior's config schema. A config of {} is stored as none.
   */
  config?: unknown;
  /**
   * The anchor field of a field-anchored use (D103): the field whose type is
   * the behavior, which holds its value and names its columns and operations.
   * Absent for a use on the whole type.
   */
  field?: string;
  /**
   * True for a use a DB table implements (D103), `implements Timers<Ticket,
   * Config>`: anchored on the type, on a table that stays a table. A use on
   * the whole type without it is @behavior's, which a General schema takes
   * (D16) and a DB type does not.
   */
  implements?: boolean;
  /**
   * The behavior's registered name: bare for a core behavior,
   * <extension>.<Name> for an extension's. A registry admits the behaviors it
   * registers.
   */
  name: string;
}

export interface BehaviorWorkerConfig {
  permissions?: string[];
  sinks?: EventSink[];
  type: string;
}

export interface BlockDef {
  content: string;
}

export interface BundleRef {
  /**
   * The bundle's registered name (D103, step 5). A registry admits the bundles
   * it declares: the core's Reservation, Barrier, Mailbox and Assignment.
   */
  name: string;
  /**
   * The values the table gives the bundle's settings, which the registry holds
   * to the bundle's settings schema and the loader substitutes into its parts'
   * configs. Settings of {} are stored as none.
   */
  settings?: unknown;
}

export interface CalendarSourceDef {
  color?: string;
  end?: string;
  field?: string;
  kind: string;
  name: string;
  occurrences?: boolean;
  owner?: string;
  permission?: string;
  title: string;
}

export interface ChannelIdentitiesDef {
}

/**
 * A condition over the fields of one value, all parts of which must hold:
 * tests by the field's name, or a value the field must equal, and the groups
 * allOf, anyOf and hasValue.
 */
export interface CheckCondition {
  allOf?: CheckCondition[];
  anyOf?: CheckCondition[];
  hasValue?: CheckHas;
  [key: string]: CheckTest | string | number | boolean | CheckCondition[] | CheckHas | undefined;
}

export interface CheckDef {
  message: string;
  name: string;
  require: CheckCondition;
  when?: CheckCondition;
}

/**
 * Another field of the value, by its name.
 */
export interface CheckFieldRef {
  field: string;
}

/**
 * Which of several fields have a value, whatever it is: exactly one of them,
 * or all or none. Each list that is set must hold.
 */
export interface CheckHas {
  allOrNone?: string[];
  exactlyOne?: string[];
}

/**
 * What a test compares a field with: another field of the value, or a value.
 */
export type CheckOperand = CheckFieldRef | string | number | boolean;

export interface CheckTest {
  between?: CheckOperand[];
  eq?: CheckOperand;
  gt?: CheckOperand;
  gte?: CheckOperand;
  in?: (string | number | boolean)[];
  isNull?: boolean;
  lt?: CheckOperand;
  lte?: CheckOperand;
  ne?: CheckOperand;
  notIn?: (string | number | boolean)[];
}

export interface ClassificationDef {
  field?: string;
  level?: string;
  monotonic?: boolean;
  overridePermission?: string;
  policy: string;
}

export interface ClassificationPolicyDef {
  className?: string;
  comment?: string;
  levels: string[];
  name: string;
}

export interface ConversationsDef {
  part: string;
}

export interface DNSPlacement {
  platform: string;
  values?: { [key: string]: unknown };
}

export interface DatabaseDecl {
  hosts: ServiceRef[];
}

export interface DecisionReceiptsConfig {
  recordRefusals?: boolean;
  signingKeyEnv?: string;
  table: string;
}

export interface DeployableImage {
  extend?: string;
  of: DeployableRef;
  packages?: string[];
}

export interface DeployableRef {
  app?: string;
  deployable?: string;
  deriver?: string;
  job?: string;
  service?: ServiceRef;
  worker?: string;
}

export interface DeployableSettings {
  concurrency?: number;
  dailyCostCapMicros?: number;
  dialect?: string;
  enabled?: boolean;
  env?: { [key: string]: EnvValue };
  externalCallers?: ExternalCaller[];
  idle?: string;
  instances?: number;
  maxInstances?: number;
  mode?: string;
  models?: { [key: string]: string };
  of: DeployableRef;
  onDeploy?: boolean;
  platform?: string;
  schedule?: string;
  tick?: string;
  timeZone?: string;
  values?: { [key: string]: unknown };
}

export interface Deriver {
  batchSize?: number;
  comment?: string;
  concurrency?: number;
  name: string;
  schemas?: string[];
}

/**
 * A field of the same type that holds the currency of an amount: a
 * Finance.Currency, or text.
 */
export interface DisplayCurrency {
  field: string;
}

/**
 * How a UI shows one Workflow state: its label, the present-progressive form
 * it shows while an instance is in the state, and a tone, what the state means
 * to a reader.
 */
export interface DisplayState {
  activeForm?: string;
  label?: string;
  tone?: 'muted' | 'active' | 'success' | 'warning' | 'danger';
}

export interface Document {
  apps?: App[];
  classificationPolicies?: ClassificationPolicyDef[];
  comment?: string;
  derivers?: Deriver[];
  description?: string;
  documents?: Documents;
  enums?: { [key: string]: EnumDef };
  extensions?: Extensions;
  imports?: Import[];
  jobs?: Job[];
  kind?: SchemaKind;
  memoryStoreDeclarations?: MemoryStoreDeclaration[];
  name?: string;
  operationSets?: OperationSet[];
  references?: ServiceRef[];
  scalars?: { [key: string]: ScalarDef };
  types?: { [key: string]: TypeDef };
  unions?: { [key: string]: UnionDef };
  workers?: Worker[];
}

export interface EnqueueCondition {
  equals?: string | number | boolean;
  field: string;
  gt?: string | number;
  gte?: string | number;
  in?: (string | number | boolean)[];
  isNull?: boolean;
  lt?: string | number;
  lte?: string | number;
  notEquals?: string | number | boolean;
  notIn?: (string | number | boolean)[];
  notNull?: boolean;
}

export interface EnqueueOnChange {
  backfill?: boolean;
  backfillOnWhenChange?: boolean;
  delaySeconds?: number;
  fields?: string[];
  message: { [key: string]: string };
  of?: string;
  on: string[];
  queue: string;
  when?: EnqueueCondition[];
}

export interface EnumDef {
  comment?: string;
  description?: string;
  name: string;
  owner?: string;
  values: EnumValueDef[];
}

export interface EnumFile {
  comment?: string;
  description?: string;
  kind: 'Enum';
  name: string;
  owner?: string;
  values: EnumValueDef[];
}

export interface EnumValueDef {
  comment?: string;
  description?: string;
  name: string;
  serializedAs?: string;
  title?: string;
}

export interface EnvValue {
  parameter?: string;
  peer?: PeerRef;
  value?: string | number | boolean;
}

export interface EnvironmentDecl {
  dns?: DNSPlacement;
  domain?: string;
  networks?: NetworkPlacement[];
  order?: number;
  parameters?: string[];
  settings?: DeployableSettings[];
  target?: string;
  uses?: { [key: string]: StackUse };
  values?: { [key: string]: unknown };
}

export interface ErasureDef {
  part: string;
}

export interface ErasureOperationsConfig {
  root: string;
}

export interface ErasureRetention {
  anonymize?: string[];
  table: string;
}

export interface ErasureRootDef {
  approval?: string;
  retentionExempt?: ErasureRetention[];
  settleDelaySeconds?: number;
}

export interface EventDef {
  description?: string;
  kind: string;
  payload?: string[];
  raise?: EventRaise;
  title?: string;
  urgency?: string;
}

export interface EventRaise {
  fields?: string[];
  on: string[];
  when?: EnqueueCondition[];
}

export interface EventSink {
  constants?: { [key: string]: string | number | boolean };
  host?: string;
  kind: string;
  map?: { [key: string]: string };
  operation?: string;
  payload?: string;
  use: string;
}

export interface ExternalCaller {
  algorithms?: string[];
  audience?: string;
  issuer: string;
  jwksUrl?: string;
  name: string;
  serves?: ServiceRef[];
  subject: string;
  subjectClaim?: string;
  to?: ServiceRef;
}

export interface Fence {
  covers?: string[];
  field: string;
}

export interface FieldDef {
  arguments?: ArgumentDef[];
  auth?: boolean;
  autoGenerated?: boolean;
  autonomy?: OperationAutonomy;
  blindIndex?: boolean;
  comment?: string;
  computed?: string;
  conflictUnit?: 'atomic' | 'keyed' | 'jsonSchema' | 'excluded';
  decrypted?: boolean;
  default?: string;
  description?: string;
  display?: FieldDisplay;
  docs?: OperationDocs;
  encrypted?: boolean;
  encryptedAtRest?: boolean;
  extensions?: Extensions;
  fileDownload?: FileDownloadDef;
  fileUpload?: FileUploadConfig;
  filter?: OperationFilter;
  halfvec?: boolean;
  hasMany?: boolean;
  hmacVerifiedProvider?: string;
  httpBinaryStream?: HTTPBinaryStreamDef;
  httpMethod?: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE';
  icon?: string;
  idempotent?: IdempotentConfig;
  inheritedFrom?: string;
  internalMetadata?: boolean;
  jsonField?: boolean;
  jsonTag?: string;
  key?: boolean;
  linkAccess?: boolean;
  manualRouteRegistration?: boolean;
  manyToMany?: boolean;
  mcp?: OperationMCP;
  mcpEvent?: MCPEventConfig;
  middleware?: MiddlewareConfig;
  name: string;
  omitEmpty?: boolean;
  orderedKeys?: boolean;
  page?: OperationPage;
  paramType?: 'query';
  permissions?: string[];
  placeholder?: string;
  platformDefault?: string;
  projectedFrom?: string;
  projectedFunction?: ProjectionFunctionCall;
  public?: boolean;
  publicAllowTenantGlobalDb?: boolean;
  purpose?: string;
  references?: ReferenceDef;
  relation?: RelationDef;
  requireOwnership?: boolean;
  required?: boolean;
  requiredNull?: boolean;
  restMethod?: string;
  restPath?: string;
  revealPermission?: string;
  richText?: RichTextDef;
  runtime?: boolean;
  searchField?: boolean;
  secret?: boolean;
  serviceCallers?: ServiceCallers;
  sourceMustProject?: boolean;
  sqlName?: string;
  subscribable?: SubscribableConfig;
  tableOperation?: TableOperation;
  temporalFormat?: string;
  title?: string;
  typeRef: TypeRef;
  uiControl?: string;
  uiHidden?: boolean;
  unique?: boolean;
  uuidVersion?: number;
  validateDimensions?: number;
  validateIn?: string[];
  validateListMax?: number;
  validateListMin?: number;
  validateMax?: number;
  validateMaxLength?: number;
  validateMin?: number;
  validateMinLength?: number;
  validatePattern?: string;
  validatePrecision?: number;
  validateScale?: number;
  validateUploadMaxBytes?: number;
  virtual?: boolean;
  webhook?: boolean;
  writeNull?: boolean;
}

/**
 * How a UI renders a field's control and its value (@display on a field).
 */
export interface FieldDisplay {
  currency?: string | DisplayCurrency;
  multiline?: boolean;
}

export interface FileDownloadDef {
  cacheControl?: string;
  contentType: string;
  contentTypes?: string[];
  disposition?: string;
  filename?: string;
  sandbox?: FileDownloadSandbox;
}

export interface FileDownloadSandbox {
  allow?: string[];
}

export interface FileUploadConfig {
  allowedExtensions?: string[];
  allowedTypes?: string[];
  category?: string;
  maxSize?: number;
}

export interface FilterField {
  kind?: string;
  name: string;
  operators?: string[];
  path?: string;
  typeRef?: TypeRef;
}

export interface GraphEpochDrop {
  column: string;
}

export interface GraphEpochFill {
  column: string;
  value: unknown;
}

export interface GraphEpochMap {
  column: string;
  values: unknown[][];
}

export interface GraphEpochRename {
  from: string;
  to: string;
}

export interface GraphEpochStep {
  epoch: number;
  kinds: { [key: string]: GraphEpochTransform[] };
}

export interface GraphEpochTransform {
  drop?: GraphEpochDrop;
  fill?: GraphEpochFill;
  map?: GraphEpochMap;
  rename?: GraphEpochRename;
}

export interface GraphMemberConfig {
  conflictGroups?: { [key: string]: string[] };
  conflictUnit?: 'member';
  graph: string;
  order?: string;
  parent?: GraphParent;
  released?: boolean;
  singleton?: boolean;
}

export interface GraphOperationsConfig {
  by?: string[];
  operations?: string[];
  overridePermission?: string;
  permissions?: { [key: string]: string[] };
  type: string;
}

export interface GraphParent {
  key: string;
  of: string;
}

export interface HTTPBinaryStreamDef {
  contentType: string;
  responseHeaders?: string[];
}

export interface IdempotencyKeysTrait {
}

export interface IdempotentConfig {
  required?: boolean;
  ttlSeconds?: number;
}

export interface IdentityFirstUser {
  permissions: string[];
  role: string;
}

export interface IdentityOAuthClients {
  metadataDocuments?: boolean;
  registration?: boolean;
}

export interface IdentityOAuthConfig {
  accessTokenTtlSeconds?: number;
  clients?: IdentityOAuthClients;
  consentPath?: string;
  grantMaxTtlSeconds?: number;
  refreshTokenTtlSeconds?: number;
  signInPath?: string;
}

export interface IdentityTableNaming {
  columns?: { [key: string]: string };
  table?: string;
}

export interface ImageConstraints {
  maxAspectRatio?: number;
  maxHeight?: number;
  maxWidth?: number;
  minAspectRatio?: number;
  requireTransparency?: boolean;
}

export interface Import {
  from?: string;
  package: string;
  types: string[];
}

export interface ImporterConfig {
  bucket?: string;
  by?: string[];
  fields: string[];
  key: string[];
  maxBytes?: number;
  maxLineBytes?: number;
  maxLines?: number;
  overridePermission?: string;
  path?: string;
  readPermission?: string;
  retentionSeconds?: number;
  type: string;
}

export interface ImportsDef {
  part: 'runs' | 'lines' | 'work';
}

export interface IndexDef {
  concurrently?: boolean;
  efConstruction?: number;
  include?: string[];
  includeDeleted?: boolean;
  keys: IndexKey[];
  lists?: number;
  m?: number;
  method?: string;
  name?: string;
  nullsNotDistinct?: boolean;
  ops?: string;
  unique?: boolean;
  where?: string;
}

/**
 * A key of an index that is an expression over the table's columns.
 */
export interface IndexExpression {
  desc?: boolean;
  expression: string;
  fields: string[];
  ops?: string;
}

/**
 * A key of an index: a field's name, after a minus sign for descending order,
 * or an expression over the table's columns.
 */
export type IndexKey = string | IndexExpression;

export interface InvitationOperationsConfig {
  path?: string;
  type: string;
}

export interface InvitationsDef {
}

export interface Job {
  comment?: string;
  name: string;
  retries?: number;
  schedule?: string;
  timeZone?: string;
  timeout?: string;
}

export interface MCPEventConfig {
  description?: string;
  event: string;
  modes?: string[];
  name: string;
  retentionSeconds?: number;
  webhookMaxTtlSeconds?: number;
}

export interface MCPEventsDef {
  endpoints?: boolean;
  part: 'log' | 'subscriptions' | 'deliveries';
}

export interface MCPEventsSetConfig {
  table: string;
}

export interface MCPIcon {
  family?: string;
  name: string;
  style?: string;
}

export interface MCPTaskConfig {
  cancellable?: boolean;
  mode?: 'optional' | 'required';
  pollIntervalMs?: number;
  ttlSeconds?: number;
}

export interface MCPTasksDef {
  part: 'tasks' | 'work';
}

export interface MCPToolAnnotations {
  destructiveHint: boolean;
  idempotentHint: boolean;
  readOnlyHint: boolean;
}

export interface MemoryStoreDeclaration {
  doc?: string;
  file?: string;
  kind: 'channel' | 'counter' | 'claim' | 'set';
  maxMembers?: number;
  maxTtlSeconds?: number;
  name: string;
  parts?: MemoryStorePart[];
  payload?: TypeRef;
  reserved?: boolean;
  symbol: string;
  ttlSeconds?: number;
}

export interface MemoryStorePart {
  format?: 'string' | 'integer' | 'boolean' | 'enum';
  name: string;
  type: TypeRef;
}

export interface MentionsDef {
  people: string;
  queue: string;
}

export interface MiddlewareConfig {
  bodyLimit?: number;
  rateLimit?: number;
  rateLimitKey?: string;
  timeout?: number;
}

export interface ModerationDef {
  part: string;
}

export interface ModerationOperationsConfig {
  ownerPermission?: string;
  table: string;
}

export interface NetworkDecl {
  members: DeployableRef[];
  peers?: { [key: string]: NetworkPeer };
}

export interface NetworkPeer {
  calls?: DeployableRef[];
  description?: string;
  os?: 'macos' | 'linux' | 'windows';
  ports?: { [key: string]: NetworkPort };
  ssh?: boolean;
}

export interface NetworkPlacement {
  enabled?: boolean;
  of: string;
  provider?: string;
  values?: { [key: string]: unknown };
}

export interface NetworkPort {
  port: number;
  protocol: 'http' | 'https' | 'tcp';
}

export interface NotifierDef {
  part: string;
}

export interface NotifyChangesDef {
  by?: string[];
}

export interface OperationAutonomy {
  class: string;
  mode?: string;
}

export interface OperationDocs {
  audience?: string;
  capability: string;
  description: string;
  doNotUseWhen?: string;
  errors?: OperationDocsError[];
  expectedRevisionPointers?: string[];
  idempotencyKeyPointers?: string[];
  lifecycle: 'draft' | 'experimental' | 'active' | 'deprecated' | 'retired';
  mappingStatus: 'mapped' | 'uncertain';
  replacement?: string;
  replayMode?: 'read_only' | 'idempotent' | 'compare_and_swap';
  success?: string;
  sunset?: string;
  title: string;
  useWhen?: string;
  visibility: 'public' | 'internal' | 'preview';
}

export interface OperationDocsError {
  code: string;
  commonCorrection: string;
  description: string;
}

export interface OperationFilter {
  argument: string;
  fields: FilterField[];
  or?: boolean;
}

export interface OperationMCP {
  _meta?: { [key: string]: unknown };
  additive?: boolean;
  annotations?: MCPToolAnnotations;
  description?: string;
  handle?: string;
  hidden: boolean;
  hiddenReason?: string;
  icon?: MCPIcon;
  name?: string;
  task?: MCPTaskConfig;
  /**
   * The invocation policy of a visible tool, under the key the registry's
   * policy names and with one of its values. The core's key is
   * invocationPolicy, with the values auto or ask.
   */
  [invocationPolicyKey: string]: unknown;
}

/**
 * The operation's list result pages by an opaque cursor (@paginated): it takes
 * the query parameters cursor and limit and answers {items, next}. A member
 * left out takes its default.
 */
export interface OperationPage {
  defaultLimit?: number;
  defaultSort?: string;
  maxLimit?: number;
}

export interface OperationSet {
  accessGrantsOperations?: AccessGrantsOperationsConfig;
  auth?: boolean;
  behaviorOperations?: BehaviorOperationsConfig;
  comment?: string;
  description?: string;
  encrypted?: boolean;
  erasureOperations?: ErasureOperationsConfig;
  extensions?: Extensions;
  graphOperations?: GraphOperationsConfig;
  importer?: ImporterConfig;
  invitationOperations?: InvitationOperationsConfig;
  mcp?: OperationSetMCP;
  mcpEvents?: MCPEventsSetConfig;
  middleware?: MiddlewareConfig;
  moderationOperations?: ModerationOperationsConfig;
  name: string;
  operations: FieldDef[];
  permissions?: string[];
  public?: boolean;
  publicAllowTenantGlobalDb?: boolean;
  rowFeatureOperations?: RowFeatureOperationsConfig;
  serviceCallers?: ServiceCallers;
  shareLinkOperations?: ShareLinkOperationsConfig;
  triageOperations?: TriageOperationsConfig;
  userAdministration?: UserAdministrationConfig;
  userSessions?: UserSessionsConfig;
  webhookEndpointOperations?: WebhookEndpointOperationsConfig;
}

export interface OperationSetFile {
  accessGrantsOperations?: AccessGrantsOperationsConfig;
  auth?: boolean;
  behaviorOperations?: BehaviorOperationsConfig;
  comment?: string;
  description?: string;
  encrypted?: boolean;
  erasureOperations?: ErasureOperationsConfig;
  extensions?: Extensions;
  graphOperations?: GraphOperationsConfig;
  importer?: ImporterConfig;
  invitationOperations?: InvitationOperationsConfig;
  kind: 'OperationSet';
  mcp?: OperationSetMCP;
  mcpEvents?: MCPEventsSetConfig;
  middleware?: MiddlewareConfig;
  moderationOperations?: ModerationOperationsConfig;
  name: string;
  operations: FieldDef[];
  permissions?: string[];
  public?: boolean;
  publicAllowTenantGlobalDb?: boolean;
  rowFeatureOperations?: RowFeatureOperationsConfig;
  serviceCallers?: ServiceCallers;
  shareLinkOperations?: ShareLinkOperationsConfig;
  triageOperations?: TriageOperationsConfig;
  userAdministration?: UserAdministrationConfig;
  userSessions?: UserSessionsConfig;
  webhookEndpointOperations?: WebhookEndpointOperationsConfig;
}

export interface OperationSetMCP {
  create?: string;
  default?: string;
  delete?: string;
  key?: string;
  list?: string;
  merge?: string;
  read?: string;
  reads?: string;
  restore?: string;
  update?: string;
  writes?: string;
}

export interface Origin {
  apis?: ServiceRef[];
  site: ServiceRef;
}

export interface PartyDef {
  title?: string;
}

export interface PeerRef {
  network: string;
  peer: string;
  port: string;
}

export interface ProjectionCollapse {
  by: string[];
  order?: ProjectionOrder[];
}

export interface ProjectionCondition {
  column: string;
  equals: string;
}

export interface ProjectionDef {
  collapse?: ProjectionCollapse;
  joins?: ProjectionJoin[];
  materialized?: boolean;
  migration: string;
  name: string;
  pool?: string;
  predicates?: ProjectionPredicate[];
  replica?: boolean;
  source: string;
  sourceSchema?: string;
}

export interface ProjectionFunctionCall {
  args: string[];
  function: string;
}

export interface ProjectionJoin {
  alias: string;
  kind: string;
  on: ProjectionJoinKey[];
  type: string;
}

export interface ProjectionJoinKey {
  left: string;
  right: string;
}

export interface ProjectionLiteral {
  bool?: boolean;
  number?: number;
  string?: string;
}

export interface ProjectionOrder {
  column: string;
  direction?: string;
  nulls?: string;
  rank?: string[];
}

export interface ProjectionPredicate {
  anyOf?: ProjectionPredicate[];
  args?: string[];
  column?: string;
  equals?: ProjectionLiteral;
  function?: string;
  inFunction?: string;
  isNull?: boolean;
  notNull?: boolean;
  optional?: boolean;
  requiredSettings?: string[];
  setting?: string;
  when?: ProjectionCondition;
}

export interface PruneReference {
  keyColumn: string;
  table: string;
  versionColumn: string;
}

export interface QueryDef {
  dialects?: string[];
  name: string;
  notNull?: string[];
  orderBy?: QueryOrderBy;
  page?: QueryPage;
  params: string;
  returns?: string;
  row: string;
  sql: string;
}

export interface QueryOrderBy {
  default?: string;
  options?: { [key: string]: string };
  pageOptions?: { [key: string]: QueryPageOrder };
  param: string;
}

export interface QueryPage {
  desc?: boolean;
  key: string[];
}

export interface QueryPageOrder {
  desc?: boolean;
  key: string[];
}

export interface QueueDef {
  backoff?: string;
  key?: string;
  keys?: string[];
  lease?: string;
  maxBackoff?: string;
  onDuplicate?: string;
  retain?: string;
  retries?: number;
  serialize?: boolean;
}

export interface RawHeritage {
  extends?: string;
  implements?: string[];
}

export interface RawSQLDef {
  after?: string;
  dialects?: string[];
  down?: string;
  id: string;
  reads?: string[];
  up: string;
}

export interface ReferenceDef {
  label?: string;
  options?: string;
  type: string;
  value?: string;
}

export interface RelationDef {
  field?: string;
  onDelete?: string;
  type?: string;
  value?: string;
  within?: { [key: string]: string };
}

export interface RichTextDef {
  blocks?: string[];
}

export interface RoleReviewConfig {
  permission: string;
}

export interface RoleSeed {
  name: string;
  permissions: string[];
}

export interface RowFeatureOperationsConfig {
  bucket?: string;
  operations?: string[];
  permissions?: { [key: string]: string[] };
  type: string;
}

export interface RowReferencesDef {
  cleared?: string;
  maxPerRow?: number;
  tables?: string[];
}

export interface RunRequestsDef {
}

export interface ScalarDef {
  caseInsensitive?: boolean;
  comment?: string;
  description?: string;
  example?: string;
  fileUpload?: FileUploadConfig;
  format?: string;
  hasCustomNormalize?: boolean;
  hasCustomParse?: boolean;
  hasCustomValidate?: boolean;
  imageConstraints?: ImageConstraints;
  languagePrimitive: 'string' | 'number' | 'boolean' | 'object';
  maxLength?: number;
  maximum?: number;
  minLength?: number;
  minimum?: number;
  name: string;
  pattern?: string;
  primitive?: string;
  reservedWords?: string[];
  reservedWordsCaseInsensitive?: boolean;
  reservedWordsMatchPartial?: boolean;
  typeMappings?: { [key: string]: string };
}

export interface ScalarFile {
  caseInsensitive?: boolean;
  comment?: string;
  description?: string;
  example?: string;
  fileUpload?: FileUploadConfig;
  format?: string;
  hasCustomNormalize?: boolean;
  hasCustomParse?: boolean;
  hasCustomValidate?: boolean;
  imageConstraints?: ImageConstraints;
  kind: 'Scalar';
  languagePrimitive: 'string' | 'number' | 'boolean' | 'object';
  maxLength?: number;
  maximum?: number;
  minLength?: number;
  minimum?: number;
  name: string;
  pattern?: string;
  primitive?: string;
  reservedWords?: string[];
  reservedWordsCaseInsensitive?: boolean;
  reservedWordsMatchPartial?: boolean;
  typeMappings?: { [key: string]: string };
}

export interface SearchableDef {
  attachments?: boolean;
  body?: string[];
  comments?: boolean;
  queue: string;
  scope?: string;
  title: string;
}

export interface SeedRows {
  key?: string[];
  rows: { [key: string]: unknown }[];
}

export interface ServerDecl {
  serves: ServiceRef[];
}

export interface ServiceCallers {
  from?: string[];
  mode: 'require' | 'allow';
}

export interface ServiceRef {
  import?: string;
  kind: 'API' | 'Bucket' | 'DB' | 'General' | 'MemoryStore' | 'Site' | 'Stack' | 'Tasks';
  name: string;
}

export interface ShareLinkOperationsConfig {
  path?: string;
  type: string;
}

export interface ShareLinksDef {
}

export interface SourceRef {
  omittedFromSource?: string[];
  target: string;
  virtual?: string[];
}

export interface StackDecl {
  deploy?: ServiceRef[];
  expose?: DeployableRef[];
  images?: DeployableImage[];
  origins?: Origin[];
  search?: ServiceRef;
}

export interface StackUse {
  audience?: string;
  environment?: string;
  services?: ServiceRef[];
  stack?: string;
  url?: string;
}

export interface StateMachine {
  field: string;
  fromNull?: string[];
  terminal?: string[];
  transitions?: StateTransition[];
}

export interface StateTransition {
  from: string;
  to?: string[];
  toNull?: boolean;
}

export interface SubscribableConfig {
  cursorField?: string;
  maxBackfillRows?: number;
  maxLifetimeSeconds?: number;
  maxStreamsPerCaller?: number;
  mcpEvent?: SubscribableMCPEventConfig;
  minIntervalMs?: number;
  mode?: 'snapshot' | 'delta';
  rerunIntervalSeconds?: number;
  retentionWindowSeconds?: number;
  watchKeys?: SubscribableWatchKey[];
  watches?: string[];
}

export interface SubscribableMCPEventConfig {
  description?: string;
  modes?: string[];
  name: string;
}

export interface SubscribableWatchKey {
  by?: SubscribableWatchKeyMember[];
  key?: string;
  table: string;
}

export interface SubscribableWatchKeyMember {
  member: string;
  param: string;
}

export interface TableOperation {
  batch?: BatchConfig;
  behaviors?: string[];
  by?: string[];
  database?: string;
  deleted?: boolean;
  export?: boolean;
  include?: TableOperationInclude[];
  input?: string;
  key?: string;
  kind?: string;
  max?: number;
  member?: string;
  of?: string;
  overridePermission?: string;
  parents?: TableOperationParent[];
  projection?: boolean;
  starts?: string[];
  tenant?: string;
  type?: string;
}

export interface TableOperationInclude {
  field: string;
  include?: TableOperationInclude[];
  many?: boolean;
  type: string;
  view: string;
}

export interface TableOperationParent {
  param: string;
  relation: string;
}

export interface TaskDecl {
  after?: string[];
  env?: { [key: string]: string };
  hermetic?: boolean;
  image?: string;
  inputs?: TaskInput[];
  name?: string;
  outputs?: TaskOutput[];
  platform?: string;
  platforms?: string[];
  run: string[];
  sections?: { [key: string]: { [key: string]: unknown } };
  services?: TaskService[];
  testReports?: TaskTestReport[];
  toolchain?: string;
  uses?: TaskUse[];
}

export interface TaskFamilyAfter {
  by?: string;
  family?: string;
  optional?: boolean;
  platform?: string;
  task?: string;
}

export interface TaskFamilyDecl {
  after?: TaskFamilyAfter[];
  env?: { [key: string]: string };
  hermetic?: boolean;
  image?: string;
  inputs?: TaskInput[];
  name?: string;
  outputs?: TaskOutput[];
  over: TaskFamilyOver;
  platform?: string;
  platforms?: string[];
  run: string[];
  sections?: { [key: string]: { [key: string]: unknown } };
  services?: TaskService[];
  testReports?: TaskTestReport[];
  toolchain?: string;
  unitOverrides?: { [key: string]: TaskFamilyUnitOverride };
  unitSections?: { [key: string]: { [key: string]: { [key: string]: unknown } } };
  uses?: TaskUse[];
}

export interface TaskFamilyOver {
  allowEmpty?: boolean;
  exclude?: string[];
  holds?: string[];
  include?: string[];
  kind: string;
  name?: string;
  spec?: { [key: string]: unknown };
}

export interface TaskFamilyUnitOverride {
  after?: TaskFamilyAfter[];
  env?: { [key: string]: string };
  inputs?: TaskInput[];
  run?: string[];
  sections?: { [key: string]: { [key: string]: unknown } };
  uses?: TaskUse[];
}

export interface TaskInput {
  kind: string;
  spec?: { [key: string]: unknown };
}

export interface TaskOutput {
  keyBy?: string;
  kind?: string;
  name: string;
  paths?: string[];
}

export interface TaskPlatformProfile {
  image?: string;
  sections?: { [key: string]: { [key: string]: unknown } };
  toolchain?: string;
}

export interface TaskService {
  command?: string[];
  image: string;
  name: string;
  privileged?: boolean;
}

export interface TaskTestReport {
  forbidSkipPatterns?: string[];
  format: string;
  minPassed?: number;
  minTests?: number;
  paths: string[];
}

export interface TaskUse {
  by?: string;
  family?: string;
  optional?: boolean;
  output: string;
  platform?: string;
  task?: string;
}

export interface TasksDecl {
  image?: string;
  platform?: string;
  platforms?: { [key: string]: TaskPlatformProfile };
  sections?: { [key: string]: { [key: string]: unknown } };
  toolchain?: string;
}

export interface TeamDef {
}

export interface TeamMembersDef {
}

export interface TenantDef {
  hostField?: string;
}

export interface TenantMembersDef {
  guests?: boolean;
}

export interface TraitConfigSchema {
  fields?: FieldDef[];
}

export interface TraitRef {
  configArgs?: { [key: string]: unknown };
  name: string;
}

export interface TriageOperationsConfig {
  party: string;
  refersTo?: string;
}

export interface TypeDef {
  accessGrants?: AccessGrantsDef;
  accessLog?: AccessLogDef;
  agents?: AgentsDef;
  allowUnknownFields?: boolean;
  attachments?: AttachmentsDef;
  audience?: AudienceDef;
  auditChain?: AuditChainDef;
  /**
   * The behaviors the type composes, in the order their checks run. A registry
   * admits the behaviors it registers: the core's and its extensions'.
   */
  behaviors?: BehaviorRef[];
  block?: BlockDef;
  bundles?: BundleRef[];
  calendarSources?: CalendarSourceDef[];
  channelIdentities?: ChannelIdentitiesDef;
  checks?: CheckDef[];
  classification?: ClassificationDef;
  comment?: string;
  conversations?: ConversationsDef;
  database?: DatabaseDecl;
  denyUnknownFields?: boolean;
  description?: string;
  display?: TypeDisplay;
  enqueueOnChange?: EnqueueOnChange[];
  envVars?: boolean;
  environment?: EnvironmentDecl;
  erasure?: ErasureDef;
  erasureRoot?: ErasureRootDef;
  events?: EventDef[];
  extends?: string;
  extensions?: Extensions;
  fences?: Fence[];
  fields?: FieldDef[];
  graphMember?: GraphMemberConfig;
  idempotencyKeys?: IdempotencyKeysTrait;
  implements?: TraitRef[];
  imports?: ImportsDef;
  indexes?: IndexDef[];
  invitations?: InvitationsDef;
  isTrait?: boolean;
  jsonField?: boolean;
  kind?: string;
  mcpEvents?: MCPEventsDef;
  mcpTasks?: MCPTasksDef;
  mentions?: MentionsDef;
  mergeable?: boolean;
  moderation?: ModerationDef;
  name: string;
  network?: NetworkDecl;
  notifier?: NotifierDef;
  notifyChanges?: NotifyChangesDef;
  optimistic?: boolean;
  owner?: string;
  party?: PartyDef;
  projection?: ProjectionDef;
  providerSlots?: { [key: string]: string };
  query?: QueryDef;
  queue?: QueueDef;
  rawHeritage?: RawHeritage;
  rawSql?: RawSQLDef[];
  role: 'DBTable' | 'APIView' | 'APIInput' | 'EmbeddedStruct' | 'APIOperationSet' | 'Trait' | 'Projection' | 'Query';
  rowReferences?: RowReferencesDef;
  runRequests?: RunRequestsDef;
  searchable?: SearchableDef;
  seedRoles?: RoleSeed[];
  seedRows?: SeedRows;
  server?: ServerDecl;
  shareLinks?: ShareLinksDef;
  source?: SourceRef;
  sqlName?: string;
  stack?: StackDecl;
  stateMachines?: StateMachine[];
  strictJSON?: boolean;
  task?: TaskDecl;
  taskFamily?: TaskFamilyDecl;
  tasks?: TasksDecl;
  team?: TeamDef;
  teamMembers?: TeamMembersDef;
  tenant?: TenantDef;
  tenantGlobal?: boolean;
  tenantMembers?: TenantMembersDef;
  tenantScoped?: boolean;
  traitConfig?: TraitConfigSchema;
  user?: UserTrait;
  userRole?: UserRoleTrait;
  versionGraph?: VersionGraphConfig;
  versioned?: boolean;
  versionedConfig?: VersionedConfig;
}

/**
 * What a UI reads to render the instances of a type (@display): what to call
 * one and many, which field is an instance's title, what a create button says,
 * the glyph shown beside its name, which fields summarize it in a list, and
 * the labels of its Workflow's states and transitions.
 */
export interface TypeDisplay {
  createLabel?: string;
  icon?: string;
  noun?: string;
  plural?: string;
  states?: { [key: string]: DisplayState };
  summaryFields?: string[];
  titleField?: string;
  transitions?: { [key: string]: { [key: string]: string } };
}

export interface TypeRef {
  elemNonNull?: boolean;
  isArray?: boolean;
  isArrayOfArrays?: boolean;
  isMap?: boolean;
  name: string;
}

export interface UnionDef {
  arms?: { [key: string]: string };
  by?: string;
  comment?: string;
  description?: string;
  name: string;
  types: string[];
}

export interface UnionFile {
  arms?: { [key: string]: string };
  by?: string;
  comment?: string;
  description?: string;
  kind: 'Union';
  name: string;
  types: string[];
}

export interface UserAdministrationConfig {
  apiKeys?: boolean;
  oauth?: boolean;
  path?: string;
  review?: RoleReviewConfig;
}

export interface UserRoleTrait {
  grant?: IdentityTableNaming;
  proposal?: IdentityTableNaming;
  review?: RoleReviewConfig;
}

export interface UserSessionsConfig {
  apiKeys?: boolean;
  defaultRoles?: string[];
  emailConfirmation?: string;
  firstUser?: IdentityFirstUser;
  noLogin?: boolean;
  noPasswords?: boolean;
  oauth?: IdentityOAuthConfig;
  path?: string;
  register?: boolean;
  registration?: string;
}

export interface UserTrait {
  apiKey?: IdentityTableNaming;
  credential?: IdentityTableNaming;
  externalIdentity?: IdentityTableNaming;
  guest?: string;
  login: string;
  name?: string;
  oauthClient?: IdentityTableNaming;
  oauthCode?: IdentityTableNaming;
  oauthGrant?: IdentityTableNaming;
  oauthToken?: IdentityTableNaming;
  session?: IdentityTableNaming;
}

export interface VersionGraphConfig {
  enqueueOnCommit?: string;
  enqueueOnRelease?: string;
  epochs?: GraphEpochStep[];
  name?: string;
  receipts?: DecisionReceiptsConfig;
  schemaEpoch?: number;
  snapshotEvery?: number;
}

export interface VersionedConfig {
  exclude?: string[];
  partitionBy?: string;
  pruneKeepReferencedBy?: PruneReference[];
  retentionDays?: number;
}

export interface WebhookEndpointOperationsConfig {
  managePermission?: string;
  table: string;
}

export interface Worker {
  behaviorWorker?: BehaviorWorkerConfig;
  comment?: string;
  concurrency?: number;
  grace?: string;
  mcp?: boolean;
  name: string;
  queue?: string;
}
