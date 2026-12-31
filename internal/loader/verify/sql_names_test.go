package verify

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/identity"
	ir "github.com/parable-work/superschematic/ir"
)

// namingSchema has LineItem, a table, and Category, which it relates to,
// edited by edit.
func namingSchema(edit func(s *ir.Schema)) *ir.Schema {
	str := ir.TypeRef{Name: "string"}
	schema := ir.NewSchema("ledger-db", ir.SchemaKindDB)
	schema.Types["Category"] = &ir.TypeDef{Name: "Category", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: str, Required: true, Key: true},
		{Name: "label", TypeRef: str, Required: true},
	}}
	schema.Types["LineItem"] = &ir.TypeDef{Name: "LineItem", Role: ir.RoleDBTable, SQLName: "lineItem", Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: str, Required: true, Key: true},
		{Name: "memo", TypeRef: str, SQLName: "memoText"},
		{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, SQLName: "categoryId"},
	}}
	if edit != nil {
		edit(schema)
	}
	return schema
}

func namingErrors(schema *ir.Schema) []string {
	r := &Result{}
	checkSQLNames(schema, r)
	checkProjections(schema, Input{}, r)
	checkQueues(schema, r)
	return errorStrings(r)
}

// TestADeclaredCheckHasItsConstraintNameAlone: a refusal says the name of the
// constraint and not its table, so no other table has a @check, or a column, of
// the name that a @check has. Two columns may share one, since no answer is told
// by it.
func TestADeclaredCheckHasItsConstraintNameAlone(t *testing.T) {
	str := ir.TypeRef{Name: "string"}
	long := strings.Repeat("a", 60)
	for _, tc := range []struct {
		say, user, role string
		column          string
		queue           *ir.QueueDef
		want            string
	}{
		{"two @checks", "role_window", "window", "label", nil, `@check window on UserRole: its constraint is ck_user_role_window, as the one of the @check role_window on User; give one of them another name`},
		{"a @check and a column", "role_label", "", "label", nil, `@check role_label on User: its constraint is ck_user_role_label, the name of the check of a column of UserRole; give the @check another name`},
		{"two that Postgres cuts to one", "role_" + long, "", long + "b", nil, "the name of the check of a column of UserRole"},
		{"other names", "role_window", "row", "label", nil, ""},
		{"a @check and one of a queue", "role_queue_window", "window", "label", &ir.QueueDef{}, `@check window on UserRole: its constraint is ck_user_role_queue_window, as the one of the @check role_queue_window on User; give one of them another name`},
		{"a @check and a column of a queue", "role_queue_label", "", "label", &ir.QueueDef{}, `@check role_queue_label on User: its constraint is ck_user_role_queue_label, the name of the check of a column of UserRole; give the @check another name`},
		{"other names than a queue's", "role_label", "window", "label", &ir.QueueDef{}, ""},
		{"a @check and a column of its own table", "note", "", "label", nil, `@check note on User: its constraint is ck_user_note, the name of the check of a column of User; give the @check another name`},
		{"two of one table that Postgres cuts to one", long + "a, " + long + "b", "", "label", nil, "as the one of the @check " + long + "a on User; give one of them another name"},
	} {
		schema := ir.NewSchema("people-db", ir.SchemaKindDB)
		for name, check := range map[string]string{"User": tc.user, "UserRole": tc.role} {
			td := &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: str, Required: true, Key: true}, {Name: "roleNote", TypeRef: str}, {Name: "note", TypeRef: str}, {Name: tc.column, TypeRef: str},
			}}
			for _, one := range strings.Split(check, ", ") {
				if one != "" {
					td.Checks = append(td.Checks, &ir.CheckDef{Name: one})
				}
			}
			if name == "UserRole" && tc.queue != nil {
				// A queue keeps an id of its own.
				td.Role, td.Queue, td.Fields = ir.RoleEmbeddedStruct, tc.queue, td.Fields[1:]
			}
			schema.Types[name] = td
		}
		switch errs := namingErrors(schema); {
		case tc.want == "" && len(errs) > 0:
			t.Errorf("%s: refused: %q", tc.say, errs)
		case tc.want != "" && (len(errs) != 1 || !strings.Contains(errs[0], tc.want)):
			t.Errorf("%s: got %q, want %q", tc.say, errs, tc.want)
		}
	}
}

// postedQueue is a queue whose @table names its table and whose @column
// names its message's field's column.
func postedQueue(s *ir.Schema) {
	s.Types["Posted"] = &ir.TypeDef{Name: "Posted", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, SQLName: "postedLines", Fields: []*ir.FieldDef{
		{Name: "lineId", TypeRef: ir.TypeRef{Name: "string"}, Required: true, SQLName: "lineId"},
	}}
}

// graphEntries makes Category a version graph's root and adds Entry, a
// member of it whose released rows are kept and whose @table names its
// table ledger_entry.
func graphEntries(s *ir.Schema) {
	str := ir.TypeRef{Name: "string"}
	s.Types["Category"].VersionGraph = &ir.VersionGraphConfig{}
	s.Types["Entry"] = &ir.TypeDef{Name: "Entry", Role: ir.RoleDBTable, SQLName: "ledger_entry", Versioned: true,
		GraphMember: &ir.GraphMemberConfig{Graph: "Category", Released: true}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: str, Required: true, Key: true},
			{Name: "note", TypeRef: str, Required: true},
			{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, Required: true},
		}}
}

// TestJoinTableNames: the join table of a @manyToMany list, which sqlgen
// names after the two tables it joins, is refused when a declared table
// has its name, as an explicit join table beside the list does, and when
// a second list of the same two tables would take it; one list alone
// loads.
func TestJoinTableNames(t *testing.T) {
	str := ir.TypeRef{Name: "string"}
	labels := func(name string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: "Category", IsArray: true}, ManyToMany: true}
	}
	one := namingSchema(func(s *ir.Schema) {
		s.Types["LineItem"].Fields = append(s.Types["LineItem"].Fields, labels("tags"))
	})
	if errs := namingErrors(one); len(errs) != 0 {
		t.Fatalf("one list: errors = %v", errs)
	}
	declared := namingSchema(func(s *ir.Schema) {
		s.Types["LineItem"].Fields = append(s.Types["LineItem"].Fields, labels("tags"))
		s.Types["LineItemCategory"] = &ir.TypeDef{Name: "LineItemCategory", Role: ir.RoleDBTable, SQLName: "lineItem_category", Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: str, Required: true, Key: true},
		}}
	})
	want := "LineItem.tags: its join table is lineItem_category, the table of LineItemCategory; give LineItemCategory another name with @table, or drop the list and keep LineItemCategory as the join, with its two relations"
	if errs := namingErrors(declared); !slices.Contains(errs, want) {
		t.Errorf("a declared table of the join's name: errors = %v, want %q", errs, want)
	}
	twice := namingSchema(func(s *ir.Schema) {
		s.Types["LineItem"].Fields = append(s.Types["LineItem"].Fields, labels("tags"), labels("moreTags"))
	})
	want = "LineItem.moreTags: its join table is lineItem_category, the join table of LineItem.tags; a table keeps one @manyToMany list of another table, so declare the second join as a table of its own, with a relation to each"
	if errs := namingErrors(twice); !slices.Contains(errs, want) {
		t.Errorf("two lists of one table: errors = %v, want %q", errs, want)
	}
}

// TestSQLNamesLoad: @table on a table and @column on its fields, a
// relation's foreign key among them, load, as they do on a queue, and
// @table and @column on a version graph's root and on its member (D85).
func TestSQLNamesLoad(t *testing.T) {
	if errs := namingErrors(namingSchema(nil)); len(errs) != 0 {
		t.Fatalf("errors = %v", errs)
	}
	if errs := namingErrors(namingSchema(postedQueue)); len(errs) != 0 {
		t.Fatalf("a queue: errors = %v", errs)
	}
	graph := namingSchema(func(s *ir.Schema) {
		graphEntries(s)
		s.Types["Category"].SQLName = "ledger_category"
	})
	if errs := namingErrors(graph); len(errs) != 0 {
		t.Fatalf("a version graph's root and member: errors = %v", errs)
	}
	// @column on a graph root's fields, its key among them, and on a
	// member's content, its key and its relation to the root (#661); an
	// audit field may name the column it has by default.
	columns := namingSchema(func(s *ir.Schema) {
		graphEntries(s)
		s.Types["Category"].Fields[0].SQLName = "category_code"
		s.Types["Category"].Fields[1].SQLName = "label_text"
		entry := s.Types["Entry"]
		entry.Fields[0].SQLName = "entry_code"
		entry.Fields[1].SQLName = "note_text"
		entry.Fields[2].SQLName = "owning_category"
		entry.Fields = append(entry.Fields, &ir.FieldDef{Name: "createdAt", TypeRef: ir.TypeRef{Name: "string"}, SQLName: "created_at"})
	})
	if errs := namingErrors(columns); len(errs) != 0 {
		t.Fatalf("@column on a version graph's root and member: errors = %v", errs)
	}
	aliased := namingSchema(func(s *ir.Schema) { s.Types["LineItem"].Fields[1].ProjectedFrom = "base.memo" })
	if errs := namingErrors(aliased); !slices.ContainsFunc(errs, func(e string) bool {
		return strings.Contains(e, "LineItem.memo: @column of an alias.field or a function is only valid on a @projection class; a table's field takes a column name, a SQL identifier with no dot")
	}) {
		t.Errorf("a table field's alias.field: errors = %v", errs)
	}
}

// TestSQLNamesRefusals: an override where the generators do not name a
// table or a column through sqlutil, and two names that collide, fail the
// load, naming the fix (D85).
func TestSQLNamesRefusals(t *testing.T) {
	str := ir.TypeRef{Name: "string"}
	for _, tc := range []struct {
		name string
		edit func(s *ir.Schema)
		want string
	}{
		{"two tables of one name", func(s *ir.Schema) { s.Types["Category"].SQLName = "lineItem" },
			"LineItem: its table is lineItem, the table of Category; give one of them another name with @table"},
		{"two columns of one name", func(s *ir.Schema) { s.Types["LineItem"].Fields[1].SQLName = "categoryId" },
			"LineItem.category: its column is categoryId, the column of LineItem.memo; give one of them another name with @column"},
		{"the version column", func(s *ir.Schema) {
			s.Types["LineItem"].Optimistic = true
			s.Types["LineItem"].Fields[1].SQLName = "_version"
		}, "LineItem.memo: its column is _version, the column a @versioned or @optimistic table keeps its version in"},
		{"a generated id", func(s *ir.Schema) {
			s.Types["LineItem"].Fields[0].Key = false
			s.Types["LineItem"].Fields[0].Name = "code"
			s.Types["LineItem"].Fields[1].SQLName = "id"
		}, "LineItem.memo: its column is id, the column the generator adds a table without a @key"},
		{"a list relation", func(s *ir.Schema) {
			s.Types["Category"].Fields = append(s.Types["Category"].Fields, &ir.FieldDef{Name: "lines", TypeRef: ir.TypeRef{Name: "LineItem", IsArray: true}, HasMany: true, SQLName: "lineIds"})
		}, "Category.lines: @column names a column, and a list relation has none"},
		{"a queue's table of a table's name", func(s *ir.Schema) {
			postedQueue(s)
			s.Types["Posted"].SQLName = "lineItem"
		}, "queue Posted's table is lineItem, the table of LineItem; rename one of them, or name one with @table"},
		{"a queue column the queue keeps", func(s *ir.Schema) {
			postedQueue(s)
			s.Types["Posted"].Fields[0].SQLName = "state"
		}, "queue Posted field lineId is the column state, which the queue keeps itself; rename the field, or name its column with @column"},
		{"two queue columns of one name", func(s *ir.Schema) {
			postedQueue(s)
			s.Types["Posted"].Fields = append(s.Types["Posted"].Fields, &ir.FieldDef{Name: "line_id", TypeRef: ir.TypeRef{Name: "string"}, SQLName: "lineId"})
		}, "queue Posted field line_id is the column lineId, the column of its field lineId; give one of them another name with @column"},
		{"a graph member's audit column", func(s *ir.Schema) {
			graphEntries(s)
			s.Types["Entry"].Fields = append(s.Types["Entry"].Fields, &ir.FieldDef{Name: "updatedBy", TypeRef: str, SQLName: "editor"})
		}, "Entry.updatedBy: @column names a column the ORMs keep, and Entry: a version graph's storage adapters write a member's updatedBy in the column updated_by (support follows)"},
		{"a graph member's field in an audit column", func(s *ir.Schema) {
			graphEntries(s)
			s.Types["Entry"].Fields[1].SQLName = "created_at"
		}, "Entry.note: @column names a column the ORMs keep, and Entry: a version graph's storage adapters write a member's createdAt in the column created_at, and would overwrite note there"},
		{"a table the graph adds", func(s *ir.Schema) {
			graphEntries(s)
			s.Types["LineItem"].SQLName = "category_commit"
		}, `LineItem: its table is category_commit, a table version graph "Category" adds; give it another name with @table`},
		{"the history table of the graph's ref", func(s *ir.Schema) {
			graphEntries(s)
			s.Types["LineItem"].SQLName = "category_ref_history"
		}, `LineItem: its table is category_ref_history, a table version graph "Category" adds; give it another name with @table`},
		{"a member's released table", func(s *ir.Schema) {
			graphEntries(s)
			s.Types["LineItem"].SQLName = "ledger_entry_released"
		}, "Entry: its released rows are kept in ledger_entry_released, the table of LineItem; give one of them another name with @table"},
		{"a member's history table", func(s *ir.Schema) {
			graphEntries(s)
			s.Types["LineItem"].SQLName = "ledger_entry_history"
		}, "LineItem: its table is ledger_entry_history, the history table of Entry; give it another name with @table"},
		{"a @jsonField type", func(s *ir.Schema) {
			s.Types["Address"] = &ir.TypeDef{Name: "Address", Role: ir.RoleDBTable, JsonField: true, SQLName: "address", Fields: []*ir.FieldDef{{Name: "line", TypeRef: str}}}
		}, "Address: @table names a table, and Address is none"},
		{"an API", func(s *ir.Schema) { s.Kind = ir.SchemaKindAPI },
			"LineItem: @table names a DB table, and ledger-db is a schema of kind API"},
		{"a projection column", func(s *ir.Schema) {
			s.Types["Report"] = &ir.TypeDef{Name: "Report", Role: ir.RoleProjection, Fields: []*ir.FieldDef{{Name: "label", TypeRef: str, SQLName: "labelText"}}}
		}, "Report.label: a projection column's @column names the alias.field it reads, such as base.label"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := namingErrors(namingSchema(tc.edit))
			if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, tc.want) }) {
				t.Fatalf("errors = %v, want one that says %q", errs, tc.want)
			}
		})
	}
}

// TestBlindIndexColumnCollision verifies that a @blindIndex companion column
// (<col>_bidx) colliding with another column of the same table is refused.
func TestBlindIndexColumnCollision(t *testing.T) {
	str := ir.TypeRef{Name: "string"}
	s := namingSchema(func(s *ir.Schema) {
		s.Types["LineItem"].Fields = append(s.Types["LineItem"].Fields,
			&ir.FieldDef{Name: "ssn", TypeRef: str, EncryptedAtRest: true, BlindIndex: true},
			&ir.FieldDef{Name: "ssnBidx", TypeRef: str},
		)
	})
	errs := namingErrors(s)
	want := "LineItem.ssnBidx: its column is ssn_bidx, the blind index column of LineItem.ssn"
	if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, want) }) {
		t.Fatalf("errors = %v, want one containing %q", errs, want)
	}
}

// TestIdentityExpandedTableNamingOverrides verifies that User.Session,
// User.Credential, and UserRole.Grant naming overrides pass identity + SQL
// name verification when valid and refuse bad identifiers, unknown fields,
// duplicate column names, and table name collisions.
func TestIdentityExpandedTableNamingOverrides(t *testing.T) {
	makeSchema := func(edit func(s *ir.Schema)) *ir.Schema {
		s := ir.NewSchema("auth-db", ir.SchemaKindDB)
		s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		s.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
		s.Types["Account"] = &ir.TypeDef{
			Name: "Account",
			Role: ir.RoleDBTable,
			User: &ir.UserTrait{
				Login: "email",
				Session: &ir.IdentityTableNaming{
					Table:   "auth_sessions",
					Columns: map[string]string{"tokenHash": "session_token_hash", "user": "account_id"},
				},
				Credential: &ir.IdentityTableNaming{
					Table:   "auth_credentials",
					Columns: map[string]string{"passwordHash": "pw_hash", "user": "account_id"},
				},
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			},
		}
		s.Types["Role"] = &ir.TypeDef{
			Name: "Role",
			Role: ir.RoleDBTable,
			UserRole: &ir.UserRoleTrait{
				Grant: &ir.IdentityTableNaming{
					Table:   "auth_role_grants",
					Columns: map[string]string{"user": "account_id", "role": "role_ref"},
				},
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			},
		}
		if edit != nil {
			edit(s)
		}
		return s
	}

	verifyAll := func(s *ir.Schema) []string {
		r := &Result{}
		checkIdentity(s, Input{}, r)
		identity.Expand(s, identity.Options{})
		checkSQLNames(s, r)
		return errorStrings(r)
	}

	if errs := verifyAll(makeSchema(nil)); len(errs) != 0 {
		t.Fatalf("valid identity overrides failed: %v", errs)
	}

	for _, tc := range []struct {
		name string
		edit func(s *ir.Schema)
		want string
	}{
		{
			name: "invalid session table identifier",
			edit: func(s *ir.Schema) { s.Types["Account"].User.Session.Table = "bad.table" },
			want: "not a SQL identifier",
		},
		{
			name: "unknown credential column field",
			edit: func(s *ir.Schema) {
				s.Types["Account"].User.Credential.Columns["nonExistent"] = "x"
			},
			want: `unknown field "nonExistent" of UserCredential`,
		},
		{
			name: "duplicate grant column override",
			edit: func(s *ir.Schema) {
				s.Types["Role"].UserRole.Grant.Columns["user"] = "same_col"
				s.Types["Role"].UserRole.Grant.Columns["role"] = "same_col"
			},
			want: "maps both user and role to column same_col",
		},
		{
			name: "session table collides with credential table",
			edit: func(s *ir.Schema) {
				s.Types["Account"].User.Credential.Table = "auth_sessions"
			},
			want: "auth_sessions",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := verifyAll(makeSchema(tc.edit))
			if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, tc.want) }) {
				t.Fatalf("errors = %v, want one containing %q", errs, tc.want)
			}
		})
	}
}

// TestIdentityAPIKeyOAuthAndProposalNamingOverrides: the User trait's
// apiKey and OAuth options and the UserRole trait's proposal name the
// tables the expansion adds, as session, credential and grant do, and are
// refused as those are, and a proposal without review is refused (#661).
func TestIdentityAPIKeyOAuthAndProposalNamingOverrides(t *testing.T) {
	makeSchema := func(edit func(s *ir.Schema)) *ir.Schema {
		s := ir.NewSchema("auth-db", ir.SchemaKindDB)
		s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		s.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
		s.Types["Account"] = &ir.TypeDef{
			Name: "Account",
			Role: ir.RoleDBTable,
			User: &ir.UserTrait{
				Login:       "email",
				APIKey:      &ir.IdentityTableNaming{Table: "auth_api_keys", Columns: map[string]string{"user": "account_id", "tokenHash": "key_hash"}},
				OAuthClient: &ir.IdentityTableNaming{Table: "auth_oauth_clients", Columns: map[string]string{"clientId": "client_key"}},
				OAuthGrant:  &ir.IdentityTableNaming{Table: "auth_oauth_grants", Columns: map[string]string{"user": "account_id", "client": "client_ref"}},
				OAuthCode:   &ir.IdentityTableNaming{Table: "auth_oauth_codes", Columns: map[string]string{"grant": "grant_ref", "codeHash": "code_digest"}},
				OAuthToken:  &ir.IdentityTableNaming{Table: "auth_oauth_tokens", Columns: map[string]string{"grant": "grant_ref"}},
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			},
		}
		s.Types["Role"] = &ir.TypeDef{
			Name: "Role",
			Role: ir.RoleDBTable,
			UserRole: &ir.UserRoleTrait{
				Review:   &ir.RoleReviewConfig{Permission: "identity.roles.review"},
				Proposal: &ir.IdentityTableNaming{Table: "auth_role_proposals", Columns: map[string]string{"proposedBy": "proposer_id", "decidedBy": "decider_id"}},
			},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			},
		}
		if edit != nil {
			edit(s)
		}
		return s
	}
	verifyAll := func(s *ir.Schema) []string {
		r := &Result{}
		checkIdentity(s, Input{}, r)
		identity.Expand(s, identity.Options{})
		checkSQLNames(s, r)
		return errorStrings(r)
	}

	s := makeSchema(nil)
	if errs := verifyAll(s); len(errs) != 0 {
		t.Fatalf("valid identity overrides failed: %v", errs)
	}
	for table, want := range map[string]string{
		ir.IdentityAPIKeyTable:       "auth_api_keys",
		ir.IdentityOAuthClientTable:  "auth_oauth_clients",
		ir.IdentityOAuthGrantTable:   "auth_oauth_grants",
		ir.IdentityOAuthCodeTable:    "auth_oauth_codes",
		ir.IdentityOAuthTokenTable:   "auth_oauth_tokens",
		ir.IdentityRoleProposalTable: "auth_role_proposals",
	} {
		if got := s.Types[table].SQLName; got != want {
			t.Errorf("%s.SQLName = %q, want %q", table, got, want)
		}
	}
	if got := fieldNamed(s.Types[ir.IdentityAPIKeyTable], "tokenHash").SQLName; got != "key_hash" {
		t.Errorf("UserApiKey.tokenHash.SQLName = %q, want key_hash", got)
	}
	if got := fieldNamed(s.Types[ir.IdentityRoleProposalTable], "decidedBy").SQLName; got != "decider_id" {
		t.Errorf("UserRoleProposal.decidedBy.SQLName = %q, want decider_id", got)
	}

	for _, tc := range []struct {
		name string
		edit func(s *ir.Schema)
		want string
	}{
		{
			name: "invalid apiKey table identifier",
			edit: func(s *ir.Schema) { s.Types["Account"].User.APIKey.Table = "bad-table" },
			want: `the User trait's apiKey.table "bad-table" is not a SQL identifier`,
		},
		{
			name: "unknown oauthToken column field",
			edit: func(s *ir.Schema) { s.Types["Account"].User.OAuthToken.Columns["user"] = "x" },
			want: `the User trait's oauthToken.columns names unknown field "user" of OAuthToken`,
		},
		{
			name: "oauthCode column override that takes a relation's default column",
			edit: func(s *ir.Schema) { s.Types["Account"].User.OAuthCode.Columns["state"] = "client_id" },
			want: "the User trait's oauthCode maps both client and state to column client_id",
		},
		{
			name: "proposal column override that collides",
			edit: func(s *ir.Schema) { s.Types["Role"].UserRole.Proposal.Columns["decidedBy"] = "proposer_id" },
			want: "the UserRole trait's proposal maps both proposedBy and decidedBy to column proposer_id",
		},
		{
			name: "proposal without review",
			edit: func(s *ir.Schema) { s.Types["Role"].UserRole.Review = nil },
			want: "the UserRole trait's proposal names the table of UserRoleProposal, which only review adds",
		},
		{
			name: "oauthGrant table collides with an authored table",
			edit: func(s *ir.Schema) {
				s.Types["Grant"] = &ir.TypeDef{Name: "Grant", Role: ir.RoleDBTable, SQLName: "auth_oauth_grants", Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				}}
			},
			want: "Grant: its table auth_oauth_grants is the table of OAuthGrant",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := verifyAll(makeSchema(tc.edit))
			if !slices.ContainsFunc(errs, func(e string) bool { return strings.Contains(e, tc.want) }) {
				t.Fatalf("errors = %v, want one containing %q", errs, tc.want)
			}
		})
	}
}
