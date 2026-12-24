package agentcatalog

import (
	"fmt"
	"slices"
	"strings"
)

// Runtime is the catalog of what a handler calls: the runtime library's
// helpers and the generated repositories' members, by language.
const Runtime = "runtime"

// The languages a runtime catalog is written for, the first the default.
var runtimeLanguages = []string{"typescript", "go", "rust"}

// RuntimeLanguages lists the languages `catalog runtime` is written for.
func RuntimeLanguages() []string { return slices.Clone(runtimeLanguages) }

// runtimeHelper is one entry of a runtime catalog. Signature is the
// declaration as Source holds it, whitespace aside, which a test checks:
// the runtimes are modules and packages of their own, so the binary cannot
// read them, and the test keeps what it says of them true.
type runtimeHelper struct {
	need      string
	signature string
	// from is where a handler imports it, or what holds it.
	from string
	// use says when, and what not to write by hand.
	use string
	// source is the file that declares it, from this repository's root.
	source string
}

type runtimeSection struct {
	title   string
	intro   string
	helpers []runtimeHelper
}

// userKeyType is what a template of the Go ORM writes the type of the
// database's user key by, which a catalog shows as the most common one.
const userKeyType = "{{ .UserIDGoType }}"

// renderRuntime writes the runtime catalog of language.
func renderRuntime(language string) ([]byte, error) {
	if language == "" {
		language = runtimeLanguages[0]
	}
	page, ok := runtimeCatalogs[language]
	if !ok {
		return nil, fmt.Errorf("no runtime catalog for %q; the languages are %s", language, strings.Join(runtimeLanguages, ", "))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Runtime helpers: %s\n\n%s\n", page.title, page.intro)
	for _, section := range page.sections {
		fmt.Fprintf(&b, "\n## %s\n", section.title)
		if section.intro != "" {
			fmt.Fprintf(&b, "\n%s\n", section.intro)
		}
		for _, h := range section.helpers {
			signature := strings.ReplaceAll(h.signature, userKeyType, "string")
			fmt.Fprintf(&b, "\n### %s\n\n```%s\n%s\n```\n\nFrom %s. %s\n", h.need, page.fence, signature, h.from, h.use)
		}
	}
	return []byte(b.String()), nil
}

type runtimePage struct {
	title    string
	fence    string
	intro    string
	sections []runtimeSection
}

const (
	tsRuntime  = "`@superschematic/http-runtime`"
	tsPostgres = "`@superschematic/http-runtime/postgres`"
	tsORM      = "the generated ORM (`deps.orm`)"
	goORM      = "the generated ORM's package"
	rustORM    = "the generated repositories"
)

var runtimeCatalogs = map[string]runtimePage{
	"typescript": {
		title: "TypeScript",
		fence: "ts",
		intro: "What an API implementation's handlers call. A handler is `async (args, ctx: RequestContext)`: `args` is decoded and checked, and the route has authenticated the caller and checked its permissions.",
		sections: []runtimeSection{
			{title: "Who a statement runs as", helpers: []runtimeHelper{
				{
					need:      "Read and write as the caller",
					signature: "as(principal: Actor | null | undefined): this;",
					from:      tsORM,
					use:       "`deps.orm` acts as the operation's caller already; `as` names another, or no one. It stamps `createdBy` and `updatedBy` and applies the row rules. Pass the principal, not its id.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Run a behavior's operation with the caller's permissions",
					signature: "export function behaviorCaller(ctx: RequestContext, options?: BehaviorCallerOptions): BehaviorCaller {",
					from:      tsRuntime,
					use:       "`deps.orm.withBehaviorCaller(behaviorCaller(ctx)).ticket.status.transition(id, { to })`. It asks the router's `permissionMatcher` about each permission the API's schema names, and carries who the principal acts for and a calling service. Do not write `withBehaviorCaller({ subject: ctx.principal.subject, permissions: ctx.principal.permissions })`, which carries none of that.",
					source:    "runtime/http/typescript/src/behavior-routes.ts",
				},
				{
					need:      "Name a caller a script or a job runs as",
					signature: "withBehaviorCaller(caller: CoreCaller | null): this;",
					from:      tsORM,
					use:       "An import script, a job or a worker has no request: `orm.asSystem().withBehaviorCaller({ subject: \"importer\", permissions: [\"data.import\"] })`.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Act as the system",
					signature: "asSystem(): this;",
					from:      tsORM,
					use:       "For a job's, a worker's or a webhook's writes. It reads every row and holds no permission by being the system, so never return what it read to a caller without checking who may see it.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Check a permission the route does not",
					signature: "export function hasAnyPermission(held: readonly string[], required: readonly string[]): boolean {",
					from:      tsRuntime,
					use:       "Prefer `@requirePermission` on the operation, which the route checks. In a handler, `(ctx.permissionMatcher ?? hasAnyPermission)(ctx.principal?.permissions ?? [], [\"tickets.close\"])`.",
					source:    "runtime/http/typescript/src/auth.ts",
				},
			}},
			{title: "Reading and writing", helpers: []runtimeHelper{
				{
					need:      "Write several rows or none",
					signature: "transaction<T>(fn: (tx: OrmTx<R, X>) => Promise<T>, options?: TransactionOptions): Promise<T>;",
					from:      tsORM,
					use:       "`tx` holds the repositories, bound to the transaction and to the same caller.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Run SQL no repository states",
					signature: "query<Row = Record<string, unknown>>(text: string | OrmQueryConfig, values?: readonly unknown[], options?: OrmQueryOptions): Promise<OrmQueryResult<Row>>;",
					from:      tsORM,
					use:       "First declare it as an `@query` in the DB service, which `deps.orm.queries.<name>` runs with typed arguments and rows. For what an `@query` cannot state, pass `{ decode: <table> }` so each row reads as its repository reads it, and convert ids with `uuidToDb`. `deps.db.query` runs outside the ORM's caller and tenant.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Pass a UUID to SQL",
					signature: "export function uuidToDb(value: unknown): string {",
					from:      tsPostgres,
					use:       "An id in TypeScript is base62 text and a `uuid` column takes the hyphenated form. A repository and an `@query` convert it; raw SQL does not.",
					source:    "runtime/http/typescript/src/uuid.ts",
				},
				{
					need:      "Read a UUID from SQL",
					signature: "export function uuidFromDb(value: unknown): string {",
					from:      tsPostgres,
					use:       "The base62 text of a `uuid` column raw SQL selected. A row read with `{ decode }` has it already.",
					source:    "runtime/http/typescript/src/uuid.ts",
				},
				{
					need:      "Import rows with their own times",
					signature: "readonly import?: ImportTimes;",
					from:      "`createOne`'s options",
					use:       "`createOne(input, { import: { createdAt, updatedAt } })`, by a caller that holds the DB service's `outputs.sql.importPermission`. Do not update the times with SQL afterwards.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Hold raw SQL to a table's audience",
					signature: "export function audienceConditions(definition: AudienceDefinition, caller: AccessCaller, args: unknown[], offset: number, write: AudienceNeed = false): string[] {",
					from:      tsPostgres,
					use:       "The `WHERE` conditions a repository adds for a table with `@audience`, for a hand-written statement over it. A repository and an `@query` add them already.",
					source:    "runtime/http/typescript/src/orm.ts",
				},
				{
					need:      "Enqueue a message",
					signature: "export async function enqueue<M, Enqueue = M>( client: QueueQueryable, queue: QueueDefinition<M, Enqueue>, message: Enqueue, options?: EnqueueOptions, ): Promise<void> {",
					from:      tsPostgres,
					use:       "Pass the transaction (`tx`) that writes the row the message is about, so both commit or neither does.",
					source:    "runtime/http/typescript/src/queue-orm.ts",
				},
			}},
			{title: "Signing people in yourself", intro: "For an app that verifies who a person is at an identity provider, over `@userSessions({ passwords: false })`.", helpers: []runtimeHelper{
				{
					need:      "Sign people in with Google or another OpenID Connect issuer",
					signature: "export function createOidcSignInRoutes(options: OidcSignInRoutesOptions): Hono {",
					from:      "`@superschematic/http-runtime/oidc`",
					use:       "The login and callback routes over the built-in sessions. `...googleOidc({ ... })` gives Google's options.",
					source:    "runtime/http/typescript/src/oidc.ts",
				},
				{
					need:      "Start a session for a user you verified",
					signature: "async issueSession(userId: string, transport: SessionTransport = 'bearer'): Promise<IssuedSession> {",
					from:      "the `IdentityService`",
					use:       "It has no caller to check, so give it only an id your code looked up from an identity it verified, never one a request chose.",
					source:    "runtime/http/typescript/src/identity/service.ts",
				},
			}},
			{title: "Answering", helpers: []runtimeHelper{
				{
					need:      "Answer a status or a header of your own",
					signature: "export class OperationResult<T> {",
					from:      tsRuntime,
					use:       "`return new OperationResult(ticket, 201, { Location: url })`. Returning the value alone answers the operation's own status.",
					source:    "runtime/http/typescript/src/envelope.ts",
				},
				{
					need:      "Refuse a request as invalid",
					signature: "export function badRequest(detail = 'Bad Request', extra: Extra = {}): HttpProblem {",
					from:      tsRuntime,
					use:       "`throw badRequest(\"...\")`. A shape or a range belongs in the schema (`Validate`), which the route checks before the handler.",
					source:    "runtime/http/typescript/src/problem.ts",
				},
				{
					need:      "Say a row does not exist",
					signature: "export function notFound(detail = 'Not Found', extra: Extra = {}): HttpProblem {",
					from:      tsRuntime,
					use:       "A repository's own `NotFoundError`, from `getOne` or a write by id, answers 500 in a handler of yours: catch it, or read with `findOne` and throw this for null.",
					source:    "runtime/http/typescript/src/problem.ts",
				},
				{
					need:      "Refuse a caller",
					signature: "export function forbidden(detail = 'Insufficient permissions', extra: Extra = {}): HttpProblem {",
					from:      tsRuntime,
					use:       "For a rule the schema cannot state. Answer `notFound` where the caller may not know the row exists.",
					source:    "runtime/http/typescript/src/problem.ts",
				},
				{
					need:      "Say the row's state does not allow it",
					signature: "export function conflict(detail = 'Conflict', extra: Extra = {}): HttpProblem {",
					from:      tsRuntime,
					use:       "A generated table operation answers a stale version and a taken key 409 by itself, and `behaviorOperation` a refused move. In a handler of yours, catch the repository's error and throw this.",
					source:    "runtime/http/typescript/src/problem.ts",
				},
				{
					need:      "Refuse input that is well formed and wrong",
					signature: "export function unprocessableEntity(detail = 'Unprocessable Entity', extra: Extra = {}): HttpProblem {",
					from:      tsRuntime,
					use:       "For a rule across fields or rows the schema cannot state.",
					source:    "runtime/http/typescript/src/problem.ts",
				},
				{
					need:      "Tell a caller to slow down",
					signature: "export function tooManyRequests(retryAfterSeconds: number, detail = 'Too Many Requests', extra: Extra = {}): HttpProblem {",
					from:      tsRuntime,
					use:       "`@rateLimit` on the operation counts and answers this; throw it for a limit of another system's.",
					source:    "runtime/http/typescript/src/problem.ts",
				},
			}},
		},
	},
	"go": {
		title: "Go",
		fence: "go",
		intro: "What an API implementation's methods call. A method takes the request's `context.Context`, which holds the caller the route authenticated.",
		sections: []runtimeSection{
			{title: "Who a statement runs as", intro: "The generated ORM reads the acting user from the context. There is no exported counterpart of TypeScript's `behaviorCaller(ctx)`: a generated `@behaviorOperations` route builds its caller itself, and a method that runs a behavior's operation builds one from the helpers below.", helpers: []runtimeHelper{
				{
					need:      "Name the acting user",
					signature: "func WithUserID(ctx context.Context, userID {{ .UserIDGoType }}) context.Context {",
					from:      goORM,
					use:       "Stamps `CreatedBy` and `UpdatedBy`. The id's type is the one of the database's user key.",
					source:    "internal/generator/ormgen/templates/database.tmpl",
				},
				{
					need:      "Name the caller of a behavior's operation",
					signature: "func WithBehaviorCaller(ctx context.Context, caller rules.Caller) context.Context {",
					from:      goORM,
					use:       "`orm.WithBehaviorCaller(ctx, rules.Caller{Subject: session.GetPrincipalID(ctx), Permissions: held})`. Without it an operation runs holding no permissions.",
					source:    "internal/generator/ormgen/templates/rules.tmpl",
				},
				{
					need:      "Expand what the caller holds",
					signature: "func MatchedPermissions(roles []Role, catalog []string, matcher Matcher) []string {",
					from:      "`runtime/http/go/session`",
					use:       "",
					source:    "runtime/http/go/session/permissions.go",
				},
				{
					need:      "Read who calls",
					signature: "func GetPrincipalID(ctx context.Context) string {",
					from:      "`runtime/http/go/session`",
					use:       "Empty on a public route. `session.GetRoles` and `session.GetPrincipalName` read the rest.",
					source:    "runtime/http/go/session/context.go",
				},
				{
					need:      "Check a permission the route does not",
					signature: "func AnyRoleCovers(roles []Role, required string) bool {",
					from:      "`runtime/http/go/session`",
					use:       "Prefer `@requirePermission` on the operation, which the route checks.",
					source:    "runtime/http/go/session/permissions.go",
				},
			}},
			{title: "Reading and writing", helpers: []runtimeHelper{
				{
					need:      "Write several rows or none",
					signature: "func (db *Database) Transaction(ctx context.Context, fn func(TxInterface) error) error {",
					from:      goORM,
					use:       "The transaction holds the repositories; an error rolls it back.",
					source:    "internal/generator/ormgen/templates/database.tmpl",
				},
				{
					need:      "Run SQL no repository states",
					signature: "func (db *Database) Query(ctx context.Context, sql string, arguments ...any) (pgx.Rows, error) {",
					from:      goORM,
					use:       "First declare it as an `@query` in the DB service, which generates a typed method.",
					source:    "internal/generator/ormgen/templates/database.tmpl",
				},
				{
					need:      "Pass a UUID to SQL",
					signature: "func UUIDToDB(text string) string {",
					from:      "`runtime/schema/go/rowrefs`",
					use:       "The hyphenated form of an id given as text. A repository converts its own keys.",
					source:    "runtime/schema/go/rowrefs/rowrefs.go",
				},
			}},
			{title: "Signing people in yourself", intro: "For an app that verifies who a person is at an identity provider, over `@userSessions({ passwords: false })`.", helpers: []runtimeHelper{
				{
					need:      "Start a session for a user you verified",
					signature: "func (s *Service) IssueSession(ctx context.Context, userID string, transport Transport) (IssuedSession, error) {",
					from:      "`runtime/http/go/identity`",
					use:       "It has no caller to check, so give it only an id your code looked up (`UserOfLogin`) from an identity it verified, never one a request chose.",
					source:    "runtime/http/go/identity/service.go",
				},
			}},
			{title: "Answering", intro: "Return an error of `runtime/http/go/apperror`; the route writes it as `application/problem+json`. Any other error answers 500 and is logged, not sent.", helpers: []runtimeHelper{
				{
					need:      "Refuse a request as invalid",
					signature: "func BadRequestError(message string, err error) *AppError {",
					from:      "`runtime/http/go/apperror`",
					use:       "A shape or a range belongs in the schema (`Validate`), which the route checks before the method.",
					source:    "runtime/http/go/apperror/apperror.go",
				},
				{
					need:      "Say a row does not exist",
					signature: "func NotFoundError(resource string, err error) *AppError {",
					from:      "`runtime/http/go/apperror`",
					use:       "`apperror.NotFoundError(\"ticket\", err)`.",
					source:    "runtime/http/go/apperror/apperror.go",
				},
				{
					need:      "Refuse a caller",
					signature: "func ForbiddenError(err error) *AppError {",
					from:      "`runtime/http/go/apperror`",
					use:       "For a rule the schema cannot state.",
					source:    "runtime/http/go/apperror/apperror.go",
				},
				{
					need:      "Say the row's state does not allow it",
					signature: "func ConflictError(message string, err error) *AppError {",
					from:      "`runtime/http/go/apperror`",
					use:       "A generated table or behavior operation answers its own conflicts.",
					source:    "runtime/http/go/apperror/apperror.go",
				},
				{
					need:      "Refuse input that is well formed and wrong",
					signature: "func UnprocessableEntityError(message string, err error) *AppError {",
					from:      "`runtime/http/go/apperror`",
					use:       "For a rule across fields or rows the schema cannot state.",
					source:    "runtime/http/go/apperror/apperror.go",
				},
				{
					need:      "Answer a database error",
					signature: "func SanitizeDatabaseError(err error) *AppError {",
					from:      "`runtime/http/go/apperror`",
					use:       "Turns a constraint's violation into the caller's error without the database's text.",
					source:    "runtime/http/go/apperror/sanitize.go",
				},
			}},
		},
	},
	"rust": {
		title: "Rust",
		fence: "rust",
		intro: "What an API implementation's methods call.",
		sections: []runtimeSection{
			{title: "Who a statement runs as", intro: "Repositories act as no one until they are told who.", helpers: []runtimeHelper{
				{
					need:      "Read the acting user from the principal",
					signature: "pub fn acting(principal: Option<&Principal>) -> Option<String> {",
					from:      "`superschematic_http_runtime::orm::routes`",
					use:       "What the repositories' `acting` takes: `repositories.acting(acting(principal))`.",
					source:    "runtime/http/rust/src/orm/routes.rs",
				},
				{
					need:      "Read and write as the caller",
					signature: "pub fn acting(self, user: Option<String>) -> Self {",
					from:      rustORM,
					use:       "Stamps `created_by` and `updated_by` and applies the row rules.",
					source:    "internal/generator/rustgen/templates/orm.tmpl",
				},
				{
					need:      "Run a behavior's operation with the caller's permissions",
					signature: "pub fn with_caller(mut self, caller: Caller) -> Self {",
					from:      rustORM,
					use:       "With `orm::routes::caller(principal, service_caller)`, which builds the caller of a request. Do not build one out of the principal's fields.",
					source:    "runtime/http/rust/src/orm/store.rs",
				},
				{
					need:      "Act as the system",
					signature: "pub fn as_system(mut self) -> Self {",
					from:      rustORM,
					use:       "For a job's or a worker's writes. It reads every row, so never return what it read to a caller without checking who may see it.",
					source:    "runtime/http/rust/src/orm/store.rs",
				},
			}},
			{title: "Signing people in yourself", intro: "For an app that verifies who a person is at an identity provider, over `@userSessions({ passwords: false })`.", helpers: []runtimeHelper{
				{
					need:      "Sign people in with Google or another OpenID Connect issuer",
					signature: "pub fn oidc_sign_in_router(flow: Arc<OidcSignInFlow>) -> axum::Router {",
					from:      "`superschematic_http_runtime::oidc`",
					use:       "The login and callback routes over the built-in sessions (`IdentitySessions`). `google_oidc` gives Google's options.",
					source:    "runtime/http/rust/src/oidc/sign_in.rs",
				},
				{
					need:      "Start a session for a user you verified",
					signature: "pub async fn issue_session(",
					from:      "the identity `Service`",
					use:       "Takes the user's id and a `Transport`. It has no caller to check, so give it only an id your code looked up (`user_of_login`) from an identity it verified, never one a request chose.",
					source:    "runtime/http/rust/src/identity/service.rs",
				},
			}},
			{title: "Answering", intro: "Return an `ApiError`; the route writes it as `application/problem+json`.", helpers: []runtimeHelper{
				{
					need:      "Refuse a request as invalid",
					signature: "pub fn bad_request(message: impl Into<String>) -> Self {",
					from:      "`superschematic_http_runtime::ApiError`",
					use:       "A shape or a range belongs in the schema (`Validate`), which the route checks before the method.",
					source:    "runtime/http/rust/src/error.rs",
				},
				{
					need:      "Say a row does not exist",
					signature: "pub fn not_found(message: impl Into<String>) -> Self {",
					from:      "`superschematic_http_runtime::ApiError`",
					use:       "After a read that found none.",
					source:    "runtime/http/rust/src/error.rs",
				},
				{
					need:      "Refuse a caller",
					signature: "pub fn forbidden(message: impl Into<String>) -> Self {",
					from:      "`superschematic_http_runtime::ApiError`",
					use:       "For a rule the schema cannot state.",
					source:    "runtime/http/rust/src/error.rs",
				},
				{
					need:      "Say the row's state does not allow it",
					signature: "pub fn conflict(message: impl Into<String>) -> Self {",
					from:      "`superschematic_http_runtime::ApiError`",
					use:       "A generated table or behavior operation answers its own conflicts.",
					source:    "runtime/http/rust/src/error.rs",
				},
				{
					need:      "Refuse input that is well formed and wrong",
					signature: "pub fn unprocessable_entity(message: impl Into<String>) -> Self {",
					from:      "`superschematic_http_runtime::ApiError`",
					use:       "For a rule across fields or rows the schema cannot state.",
					source:    "runtime/http/rust/src/error.rs",
				},
				{
					need:      "Tell a caller to slow down",
					signature: "pub fn too_many_requests(message: impl Into<String>) -> Self {",
					from:      "`superschematic_http_runtime::ApiError`",
					use:       "`@rateLimit` on the operation counts and answers this; return it for a limit of another system's.",
					source:    "runtime/http/rust/src/error.rs",
				},
			}},
		},
	},
}
