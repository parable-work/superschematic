package topcoat

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/uimodel"
)

// conversationsModel holds the Conversation UI generated in conversations.rs:
//   - Threads: Comments behavior conversation threads (@behaviorOperations where Behavior == "Comments")
//   - TriageCards: D157 held-message conversation cards (@triageOperations detail pages)
//   - Timelines: D157 inbound/outbound message timelines (collections over @conversations("messages")
//     or message types carrying direction, body, and channel/via)
type conversationsModel struct {
	Threads       []*commentsThread
	TriageCards   []*triageCard
	Timelines     []*d157Timeline
	OwnParams     []string
	PageParams    []string
	RecordImports []string
	NeedIsoTime   bool
	NeedEpochTime bool
	NeedChoices   bool
	NeedControls  bool
}

// Empty reports whether the crate has no conversation components or pages.
func (m *conversationsModel) Empty() bool {
	return m == nil || (len(m.Threads) == 0 && len(m.TriageCards) == 0 && len(m.Timelines) == 0)
}

// HasPages reports whether conversations.rs mounts dedicated conversation routes.
func (m *conversationsModel) HasPages() bool {
	return m != nil && len(m.Threads) > 0
}

// HasPosts reports whether any Comments thread exposes a write action (post, edit,
// deleteMessage, react, unreact, markRead).
func (m *conversationsModel) HasPosts() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.HasAnyPost() {
			return true
		}
	}
	return false
}

// HasEditOrDelete reports whether any Comments thread exposes edit or deleteMessage.
func (m *conversationsModel) HasEditOrDelete() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.EditOp != nil || t.DeleteOp != nil {
			return true
		}
	}
	return false
}

// HasModeratePermission reports whether any Comments thread checks a moderatePermission.
func (m *conversationsModel) HasModeratePermission() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.ModeratePermission != "" && (t.EditOp != nil || t.DeleteOp != nil) {
			return true
		}
	}
	return false
}

// HasReact reports whether any Comments thread exposes react or unreact.
func (m *conversationsModel) HasReact() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.ReactOp != nil || t.UnreactOp != nil {
			return true
		}
	}
	return false
}

// HasMarkRead reports whether any Comments thread exposes markRead.
func (m *conversationsModel) HasMarkRead() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.MarkReadOp != nil {
			return true
		}
	}
	return false
}

// HasPostOp reports whether any Comments thread exposes post.
func (m *conversationsModel) HasPostOp() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.PostOp != nil {
			return true
		}
	}
	return false
}

// HasEditOp reports whether any Comments thread exposes edit.
func (m *conversationsModel) HasEditOp() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.EditOp != nil {
			return true
		}
	}
	return false
}

// HasDeleteOp reports whether any Comments thread exposes deleteMessage.
func (m *conversationsModel) HasDeleteOp() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.DeleteOp != nil {
			return true
		}
	}
	return false
}

// HasMapImport reports whether any POST handler builds a serde_json::Map.
func (m *conversationsModel) HasMapImport() bool {
	return m.HasPostOp() || m.HasMarkRead()
}

// HasJsonMacro reports whether any thread handler uses serde_json::json!.
func (m *conversationsModel) HasJsonMacro() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.ListOp != nil || t.EditOp != nil || t.DeleteOp != nil || t.ReactOp != nil || t.UnreactOp != nil {
			return true
		}
	}
	return false
}

// HasTrailDecode reports whether trail() calls pages::decode.
func (m *conversationsModel) HasTrailDecode() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if len(t.Params) == 1 && len(t.TrailWords) == 1 {
			return true
		}
	}
	return false
}

// HasAnySection reports whether any Comments thread is embedded on a parent item page.
func (m *conversationsModel) HasAnySection() bool {
	if m == nil {
		return false
	}
	for _, t := range m.Threads {
		if t.ParentIdent != "" {
			return true
		}
	}
	return false
}

// commentsThread is one Comments behavior conversation on a table's use.
type commentsThread struct {
	Ident              string
	Type               string
	Use                string
	UseSlug            string
	Title              string
	ParentIdent        string
	ParentPlural       string
	ParentNoun         string
	ParentListPath     string
	ParentDetail       bool
	BasePath           string
	HrefExpr           string
	ParentHrefExpr     string
	TrailWords         []string
	Params             []string
	KeyParam           string
	ModeratePermission string
	ListOp             *commentsOp
	PostOp             *commentsOp
	EditOp             *commentsOp
	DeleteOp           *commentsOp
	ReactOp            *commentsOp
	UnreactOp          *commentsOp
	MarkReadOp         *commentsOp
	pages              *pagesModel
}

// HasAnyPost reports whether the thread exposes any write form action.
func (t *commentsThread) HasAnyPost() bool {
	return t.PostOp != nil || t.EditOp != nil || t.DeleteOp != nil || t.ReactOp != nil || t.UnreactOp != nil || t.MarkReadOp != nil
}

// With returns the route-control attribute fragment for a conversation page route.
func (t *commentsThread) With(method, path string) string {
	if t.pages == nil {
		return ""
	}
	for _, p := range t.pages.Controlled {
		if !p.Shard && p.Method == method && p.Path == path {
			own := "None"
			if p.Own >= 0 {
				own = "Some(crate::pages::place::" + t.pages.Controls[p.Own].Place() + ")"
			}
			places := make([]string, len(p.Called))
			for i, at := range p.Called {
				places[i] = "crate::pages::place::" + t.pages.Controls[at].Place()
			}
			return ", with(crate::pages::Meets { own: " + own + ", called: &[" + strings.Join(places, ", ") + "] })"
		}
	}
	return ""
}

// commentsOp is one operation of a Comments behavior thread.
type commentsOp struct {
	Name         string
	Snake        string
	Const        string
	RequiresAuth bool
	Endpoint     generator.RustEndpoint
}

// convField describes a record field read by a conversation component.
type convField struct {
	Name     string
	JSONName string
	Type     string
	Optional bool
}

// OptStr returns a Rust expression of type Option<&str> from varName.
func (f *convField) OptStr(varName string) string {
	if f == nil {
		return "None::<&str>"
	}
	if f.Optional {
		return varName + "." + f.Name + ".as_deref().filter(|v| !v.is_empty())"
	}
	return "(! " + varName + "." + f.Name + ".is_empty()).then_some(" + varName + "." + f.Name + ".as_str())"
}

// Str returns a Rust expression of type &str from varName.
func (f *convField) Str(varName string) string {
	if f == nil {
		return `""`
	}
	if f.Optional {
		return varName + "." + f.Name + ".as_deref().unwrap_or_default()"
	}
	return varName + "." + f.Name + ".as_str()"
}

// IdString returns a Rust expression of type String from varName.
func (f *convField) IdString(varName string) string {
	if f == nil {
		return "String::new()"
	}
	switch f.Type {
	case "String":
		return varName + "." + f.Name + ".clone()"
	case "Option<String>":
		return varName + "." + f.Name + ".clone().unwrap_or_default()"
	case "i64":
		return varName + "." + f.Name + ".to_string()"
	case "Option<i64>":
		return varName + "." + f.Name + ".map(|v| v.to_string()).unwrap_or_default()"
	default:
		return "String::new()"
	}
}

// convAttachField describes an attachment list field on a record.
type convAttachField struct {
	Name      string
	Optional  bool
	ItemName  *convField
	ItemMedia *convField
	ItemSize  *convField
}

// triageCard renders a D157 held-message conversation card on a triage detail page.
type triageCard struct {
	Ident            string
	Record           string
	FromField        *convField
	ChannelField     *convField
	SlotField        *convField
	BodyField        *convField
	SubjectField     *convField
	ReceivedAtField  *convField
	TrustField       *convField
	StateField       *convField
	DispositionField *convField
	AttachmentsField *convAttachField
}

// d157Timeline renders a D157 inbound/outbound message collection as a conversation timeline.
type d157Timeline struct {
	Ident            string
	Record           string
	PluralLower      string
	Linked           bool
	IDField          *convField
	DirectionField   *convField
	BodyField        *convField
	ChannelField     *convField
	AuthorField      *convField
	FromAddressField *convField
	ForSubjectField  *convField
	PartyField       *convField
	SubjectField     *convField
	TimestampField   *convField
	TrustField       *convField
	StateField       *convField
	DispositionField *convField
	InReplyToField   *convField
	AttachmentsField *convAttachField
}

// hasCommentsEndpoints reports whether api exposes any Comments @behaviorOperations
// listMessages or post endpoint, so pagesOf still emits the console layout even on
// a standalone behavior-only API like fixture-comments-api.
func hasCommentsEndpoints(api *generator.RustAPI) bool {
	if api == nil {
		return false
	}
	for _, e := range api.AllEndpoints() {
		if e.Behavior != nil && e.Behavior.Behavior == "Comments" &&
			(e.Behavior.Operation == "listMessages" || e.Behavior.Operation == "post") {
			return true
		}
	}
	return false
}

// conversationsOf inspects the API's Comments behavior operations, triage resources,
// and D157 message collections and wires them into out.Pages.
func conversationsOf(api *generator.RustAPI, schemas schemaSet, out *crate) (*conversationsModel, error) {
	if out.Pages == nil {
		return nil, nil
	}
	m := &conversationsModel{}
	recordByName := map[string]record{}
	for _, rec := range out.Records {
		recordByName[rec.Name] = rec
	}
	pageParamSet := map[string]bool{}
	for _, p := range out.Pages.Params {
		pageParamSet[p.Name] = true
	}
	ownParamSet := map[string]bool{}
	usedPageParamSet := map[string]bool{}
	recordImports := map[string]bool{}

	// 1. Comments behavior threads (@behaviorOperations where Behavior == "Comments").
	threads := collectCommentsThreads(api, schemas, out.Pages)
	for _, t := range threads {
		for _, p := range t.Params {
			if pageParamSet[p] {
				usedPageParamSet[p] = true
			} else {
				ownParamSet[p] = true
			}
		}
		registerThreadControls(out.Pages, t, m)
	}
	m.Threads = threads
	if len(m.Threads) > 0 {
		m.NeedEpochTime = true
	}

	// 2. Triage held-message cards and D157 message timelines.
	for _, r := range out.Pages.Resources {
		if r.Detail != nil && r.Detail.c.d.endpoint.Triage != nil &&
			r.Detail.c.d.endpoint.Triage.Operation == ir.TriageOpMessage {
			if rec, ok := recordByName[r.DetailRecord]; ok {
				if card := buildTriageCard(r.Ident, rec, recordByName); card != nil {
					m.TriageCards = append(m.TriageCards, card)
					r.TriageCardFn = r.Ident + "_triage_card"
					recordImports[rec.Name] = true
					if card.ReceivedAtField != nil {
						m.NeedIsoTime = true
					}
				}
			}
		}
		if r.List != nil && r.List.c.d.endpoint.Triage == nil {
			elemName := r.List.c.d.op.TypeRef.Name
			if isD157MessageType(schemas, elemName) {
				if rec, ok := recordByName[r.RowRecord]; ok {
					if tl := buildD157Timeline(r, rec, recordByName); tl != nil {
						m.Timelines = append(m.Timelines, tl)
						r.TimelineFn = r.Ident + "_timeline"
						if r.Create != nil {
							r.InlineCompose = true
						}
						recordImports[rec.Name] = true
						m.NeedChoices = true
						if tl.TimestampField != nil {
							m.NeedIsoTime = true
						}
					}
				}
			}
		}
	}

	// Drop unused table view imports in pages.rs for resources rendered as timelines.
	if len(m.Timelines) > 0 {
		usedTables := map[string]bool{}
		for _, r := range out.Pages.Resources {
			if r.List != nil && r.TimelineFn == "" && r.RowTable != "" {
				usedTables[r.RowTable] = true
			}
		}
		for _, r := range out.Pages.Resources {
			if r.TimelineFn != "" && r.RowTable != "" && !usedTables[r.RowTable] {
				delete(out.Pages.imports["views"], r.RowTable)
			}
		}
		// Timelines do not render sortable table headers, so clear SortColumns on
		// timeline resources to avoid unused `sorted` variables in pages.rs.
		anySorted := false
		for _, r := range out.Pages.Resources {
			if r.TimelineFn != "" {
				r.SortColumns = nil
			}
			if len(r.SortColumns) > 0 {
				anySorted = true
			}
		}
		if !anySorted {
			delete(out.Pages.uses, "sorting")
			delete(out.Pages.imports["views"], "Sorted")
		}
	}

	if m.Empty() {
		return nil, nil
	}
	m.OwnParams = slices.Sorted(maps.Keys(ownParamSet))
	m.PageParams = slices.Sorted(maps.Keys(usedPageParamSet))
	m.RecordImports = slices.Sorted(maps.Keys(recordImports))
	return m, nil
}

// collectCommentsThreads groups Comments @behaviorOperations endpoints by (Type, Use),
// matches each thread to its parent pageResource when present (without colliding with
// existing sub-resource routes), and computes its console routes and metadata.
func collectCommentsThreads(api *generator.RustAPI, schemas schemaSet, pages *pagesModel) []*commentsThread {
	if api == nil {
		return nil
	}
	type groupKey struct {
		typ string
		use string
	}
	groups := map[groupKey][]*commentsOp{}
	for _, e := range api.AllEndpoints() {
		if e.Behavior == nil || e.Behavior.Behavior != "Comments" || e.Behavior.Table {
			continue
		}
		key := groupKey{typ: e.Behavior.Type, use: e.Behavior.Use}
		groups[key] = append(groups[key], &commentsOp{
			Name:         e.Behavior.Operation,
			Snake:        e.SnakeName(),
			Const:        e.ConstName(),
			RequiresAuth: e.RequiresAuth,
			Endpoint:     e,
		})
	}
	if len(groups) == 0 {
		return nil
	}
	keys := make([]groupKey, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b groupKey) int {
		if a.typ != b.typ {
			return strings.Compare(a.typ, b.typ)
		}
		return strings.Compare(a.use, b.use)
	})

	takenPaths := map[string]bool{}
	for _, r := range pages.Resources {
		takenPaths[r.Path] = true
		if r.Detail != nil {
			takenPaths[r.ItemPath] = true
		}
	}
	usedIdents := map[string]bool{}

	var out []*commentsThread
	for _, k := range keys {
		ops := groups[k]
		byOp := map[string]*commentsOp{}
		for _, op := range ops {
			byOp[op.Name] = op
		}
		if byOp["listMessages"] == nil && byOp["post"] == nil {
			continue
		}
		useSlug := kebabWord(k.use)
		if useSlug == "" {
			useSlug = "comments"
		}
		title := uimodel.Humanize(k.use)
		if title == "" {
			title = "Comments"
		}

		parent := matchParentResource(pages, schemas, k.typ)
		thread := &commentsThread{
			Type:               k.typ,
			Use:                k.use,
			UseSlug:            useSlug,
			Title:              title,
			ModeratePermission: commentsModeratePermission(schemas, k.typ, k.use),
			ListOp:             byOp["listMessages"],
			PostOp:             byOp["post"],
			EditOp:             byOp["edit"],
			DeleteOp:           byOp["deleteMessage"],
			ReactOp:            byOp["react"],
			UnreactOp:          byOp["unreact"],
			MarkReadOp:         byOp["markRead"],
			pages:              pages,
		}

		if parent != nil {
			candidatePath := parent.ItemPath + "/" + useSlug
			if takenPaths[candidatePath] {
				useSlug = useSlug + "-thread"
				candidatePath = parent.ItemPath + "/" + useSlug
			}
			takenPaths[candidatePath] = true
			thread.UseSlug = useSlug
			thread.ParentIdent = parent.Ident
			thread.ParentPlural = parent.Plural
			thread.ParentNoun = parent.Noun
			if parent.List != nil {
				thread.ParentListPath = parent.Path
			}
			thread.ParentDetail = parent.Detail != nil
			thread.BasePath = candidatePath
			thread.Params = append([]string(nil), parent.ItemParams...)
			thread.KeyParam = parent.Item
			thread.TrailWords = splitWords(parent.Words)
			thread.HrefExpr = formatHrefExpr(candidatePath, thread.Params)
			thread.ParentHrefExpr = formatHrefExpr(parent.ItemPath, thread.Params)

			ident := uniqueIdent(parent.Ident+"_"+snakeWord(k.use), usedIdents)
			thread.Ident = ident
			parent.Threads = append(parent.Threads, thread)
		} else {
			typeSlug := kebabWord(k.typ)
			if typeSlug == "" {
				typeSlug = "item"
			}
			keyParam := "id"
			if first := ops[0]; first.Endpoint.Behavior.KeyField != "" {
				keyParam = snakeWord(first.Endpoint.Behavior.KeyField)
			}
			candidatePath := pages.Prefix + "/" + typeSlug + "/{" + keyParam + "}/" + useSlug
			if takenPaths[candidatePath] {
				useSlug = useSlug + "-thread"
				candidatePath = pages.Prefix + "/" + typeSlug + "/{" + keyParam + "}/" + useSlug
			}
			takenPaths[candidatePath] = true
			thread.UseSlug = useSlug
			thread.ParentPlural = uimodel.Humanize(k.typ)
			thread.ParentNoun = uimodel.Humanize(k.typ)
			thread.BasePath = candidatePath
			thread.Params = []string{keyParam}
			thread.KeyParam = keyParam
			thread.TrailWords = []string{typeSlug}
			thread.HrefExpr = formatHrefExpr(candidatePath, thread.Params)

			ident := uniqueIdent(snakeWord(k.typ)+"_"+snakeWord(k.use), usedIdents)
			thread.Ident = ident
		}
		out = append(out, thread)
	}
	return out
}

func uniqueIdent(base string, used map[string]bool) string {
	ident := base
	for i := 2; used[ident]; i++ {
		ident = fmt.Sprintf("%s_%d", base, i)
	}
	used[ident] = true
	return ident
}

func splitWords(words string) []string {
	var out []string
	for _, part := range strings.Split(words, "/") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// formatHrefExpr produces a Rust format! expression that fills each {param}
// placeholder in path with crate::pages::encode(param).
func formatHrefExpr(path string, params []string) string {
	if len(params) == 0 {
		return rustString(path) + ".to_owned()"
	}
	fmtStr := path
	args := make([]string, len(params))
	for i, p := range params {
		fmtStr = strings.Replace(fmtStr, "{"+p+"}", "{}", 1)
		args[i] = "crate::pages::encode(" + p + ")"
	}
	return "format!(" + rustString(fmtStr) + ", " + strings.Join(args, ", ") + ")"
}

// sourceTypeName extracts the unqualified type name from a SourceRef ("db.Message" -> "Message").
func sourceTypeName(src *ir.SourceRef) string {
	if src == nil || src.Target == "" {
		return ""
	}
	if _, name, ok := strings.Cut(src.Target, "."); ok {
		return name
	}
	return src.Target
}

// matchParentResource finds a pageResource with a Detail page corresponding to tableType.
func matchParentResource(pages *pagesModel, schemas schemaSet, tableType string) *pageResource {
	wantLower := strings.ToLower(tableType)
	wantKebab := kebabWord(tableType)
	var byName *pageResource
	for _, r := range pages.Resources {
		if r.Detail == nil {
			continue
		}
		retName := r.Detail.c.d.op.TypeRef.Name
		if td := schemas.objectType(retName); td != nil {
			if td.Name == tableType || sourceTypeName(td.Source) == tableType {
				return r
			}
		}
		if strings.EqualFold(retName, tableType) ||
			strings.EqualFold(retName, tableType+"View") ||
			strings.EqualFold(retName, tableType+"Detail") {
			if byName == nil {
				byName = r
			}
		}
		words := strings.ToLower(r.Words)
		if words == wantKebab || words == wantKebab+"s" || words == wantLower || words == wantLower+"s" {
			if byName == nil {
				byName = r
			}
		}
	}
	return byName
}

// commentsModeratePermission reads moderatePermission from the DB schema's Comments behavior config.
func commentsModeratePermission(schemas schemaSet, tableType, useID string) string {
	for _, s := range schemas {
		td := s.Types[tableType]
		if td == nil {
			continue
		}
		for _, b := range td.Behaviors {
			if b.Name != "Comments" {
				continue
			}
			id := b.Field
			if id == "" {
				id = b.Name
			}
			if id != useID && useID != "Comments" {
				continue
			}
			if len(b.Config) == 0 {
				continue
			}
			var cfg struct {
				ModeratePermission string `json:"moderatePermission"`
			}
			if err := json.Unmarshal(b.Config, &cfg); err == nil && cfg.ModeratePermission != "" {
				return cfg.ModeratePermission
			}
		}
	}
	return ""
}

// registerThreadControls adds route controls (@rateLimit, @bodyLimit, @timeout) for
// a Comments thread's routes to pagesModel so PageControls enforces them uniformly.
func registerThreadControls(pages *pagesModel, t *commentsThread, m *conversationsModel) {
	at := map[string]int{}
	for i, c := range pages.Controls {
		at[c.key()] = i
	}
	place := func(controls routeControls) int {
		if !controls.HasControls() {
			return -1
		}
		i, ok := at[controls.key()]
		if !ok {
			i = len(pages.Controls)
			at[controls.key()] = i
			pages.Controls = append(pages.Controls, controls)
		}
		return i
	}
	add := func(method, path string, op *commentsOp) {
		if op == nil {
			return
		}
		own := controlsOf(op.Endpoint)
		idx := place(own)
		if idx < 0 {
			return
		}
		pages.Controlled = append(pages.Controlled, controlledPage{
			Method: method,
			Path:   path,
			Own:    idx,
		})
		pages.use("controls")
		pages.NeedsControlsPub = true
		m.NeedControls = true
	}
	add("GET", t.BasePath, t.ListOp)
	add("POST", t.BasePath+"/post", t.PostOp)
	add("POST", t.BasePath+"/edit", t.EditOp)
	add("POST", t.BasePath+"/delete", t.DeleteOp)
	add("POST", t.BasePath+"/react", t.ReactOp)
	add("POST", t.BasePath+"/unreact", t.UnreactOp)
	add("POST", t.BasePath+"/mark-read", t.MarkReadOp)
}

// isD157MessageType reports whether typeName represents a D157 conversation message
// (marked @conversations("messages"), sourced from one, or carrying direction + body + channel/via).
func isD157MessageType(schemas schemaSet, typeName string) bool {
	td := schemas.objectType(typeName)
	if td == nil {
		return false
	}
	if td.Conversations != nil && td.Conversations.Part == ir.MessagesPart {
		return true
	}
	if srcName := sourceTypeName(td.Source); srcName != "" {
		if src := schemas.objectType(srcName); src != nil &&
			src.Conversations != nil && src.Conversations.Part == ir.MessagesPart {
			return true
		}
	}
	var hasDirection, hasBody, hasChannel bool
	for _, f := range td.Fields {
		switch f.Name {
		case "direction":
			hasDirection = true
		case "body":
			hasBody = true
		case "via", "channel", "channelKind":
			hasChannel = true
		}
	}
	return hasDirection && hasBody && hasChannel
}

func findConvField(rec record, jsonNames ...string) *convField {
	for _, want := range jsonNames {
		for _, f := range rec.Fields {
			if f.JSONName == want {
				return &convField{
					Name:     f.Name,
					JSONName: f.JSONName,
					Type:     f.Type,
					Optional: f.Optional,
				}
			}
		}
	}
	return nil
}

func findStringConvField(rec record, jsonNames ...string) *convField {
	for _, want := range jsonNames {
		for _, f := range rec.Fields {
			if f.JSONName == want && (f.Type == "String" || f.Type == "Option<String>") {
				return &convField{
					Name:     f.Name,
					JSONName: f.JSONName,
					Type:     f.Type,
					Optional: f.Optional,
				}
			}
		}
	}
	return nil
}

func findAttachConvField(rec record, recordByName map[string]record) *convAttachField {
	for _, f := range rec.Fields {
		if f.JSONName != "attachments" {
			continue
		}
		inner := f.Type
		optional := false
		if strings.HasPrefix(inner, "Option<") && strings.HasSuffix(inner, ">") {
			optional = true
			inner = strings.TrimSuffix(strings.TrimPrefix(inner, "Option<"), ">")
		}
		if !strings.HasPrefix(inner, "Vec<") || !strings.HasSuffix(inner, ">") {
			continue
		}
		elemRecordName := strings.TrimSuffix(strings.TrimPrefix(inner, "Vec<"), ">")
		elemRec, ok := recordByName[elemRecordName]
		if !ok {
			continue
		}
		itemName := findStringConvField(elemRec, "name", "filename", "fileName", "title", "id")
		if itemName == nil {
			continue
		}
		return &convAttachField{
			Name:      f.Name,
			Optional:  optional,
			ItemName:  itemName,
			ItemMedia: findStringConvField(elemRec, "mediaType", "contentType", "mimeType"),
			ItemSize:  findConvField(elemRec, "size", "sizeBytes", "bytes"),
		}
	}
	return nil
}

func buildTriageCard(ident string, rec record, recordByName map[string]record) *triageCard {
	from := findStringConvField(rec, "fromAddress", "from", "sender")
	channel := findStringConvField(rec, "channel", "via", "channelKind")
	body := findStringConvField(rec, "body")
	if from == nil || channel == nil || body == nil {
		return nil
	}
	return &triageCard{
		Ident:            ident,
		Record:           rec.Name,
		FromField:        from,
		ChannelField:     channel,
		SlotField:        findStringConvField(rec, "slot"),
		BodyField:        body,
		SubjectField:     findStringConvField(rec, "subject"),
		ReceivedAtField:  findStringConvField(rec, "at", "receivedAt", "createdAt"),
		TrustField:       findStringConvField(rec, "trust"),
		StateField:       findStringConvField(rec, "state", "triage"),
		DispositionField: findStringConvField(rec, "disposition"),
		AttachmentsField: findAttachConvField(rec, recordByName),
	}
}

func buildD157Timeline(r *pageResource, rec record, recordByName map[string]record) *d157Timeline {
	dir := findStringConvField(rec, "direction")
	body := findStringConvField(rec, "body")
	channel := findStringConvField(rec, "via", "channel", "channelKind")
	if dir == nil || body == nil || channel == nil {
		return nil
	}
	return &d157Timeline{
		Ident:            r.Ident,
		Record:           rec.Name,
		PluralLower:      r.PluralLower(),
		Linked:           r.Linked(),
		IDField:          findConvField(rec, "id"),
		DirectionField:   dir,
		BodyField:        body,
		ChannelField:     channel,
		AuthorField:      findStringConvField(rec, "author", "sender"),
		FromAddressField: findStringConvField(rec, "fromAddress", "from"),
		ForSubjectField:  findStringConvField(rec, "forSubject", "for"),
		PartyField:       findStringConvField(rec, "party"),
		SubjectField:     findStringConvField(rec, "subject"),
		TimestampField:   findStringConvField(rec, "at", "receivedAt", "sentAt", "createdAt"),
		TrustField:       findStringConvField(rec, "trust"),
		StateField:       findStringConvField(rec, "state"),
		DispositionField: findStringConvField(rec, "disposition"),
		InReplyToField:   findStringConvField(rec, "inReplyTo", "parentId"),
		AttachmentsField: findAttachConvField(rec, recordByName),
	}
}

// kebabWord turns a CamelCase or snake_case identifier into kebab-case (ASCII).
func kebabWord(name string) string {
	var b strings.Builder
	for i, r := range name {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 && b.Len() > 0 {
				prev := name[i-1]
				if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') {
					b.WriteByte('-')
				}
			}
			b.WriteByte(byte(r - 'A' + 'a'))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteByte(byte(r))
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
