package tswriter

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

func init() {
	symbolPackages["tenant"] = "@superschematic/db"
	symbolPackages["tenantMembers"] = "@superschematic/db"
	symbolPackages["tenantScoped"] = "@superschematic/db"
	symbolPackages["tenantGlobal"] = "@superschematic/db"
	symbolPackages["erasureRoot"] = "@superschematic/db"
	symbolPackages["erasure"] = "@superschematic/db"
	symbolPackages["erasureOperations"] = "@superschematic/api"
	symbolPackages["imports"] = "@superschematic/db"
	symbolPackages["importer"] = "@superschematic/api"
	symbolPackages["classificationPolicy"] = "@superschematic/db"
	symbolPackages["classification"] = "@superschematic/db"
	symbolPackages["mcpTasks"] = "@superschematic/db"
	symbolPackages["mcpEvent"] = "@superschematic/api"
	symbolPackages["webhookEndpointOperations"] = "@superschematic/api"
}

// emitTableFeatureDecorators writes the declarations of a DB class that
// turn on a feature of the platform, each as the decorator the registry
// reads it from: the calendar's sources (D152), events, the notifier and
// channel identities (D153), references and attachments (D154), search
// (D155), the audience, the grants and the access log (D156), parties,
// the conversations and the run requests (D157), and an API's provider
// slots (D159). The fields and tables the loader adds for each are left
// out (writer.withoutExpansion), and reading the declaration back adds
// them again.
func (e *emitter) emitTableFeatureDecorators(def *ir.TypeDef) {
	for _, source := range def.CalendarSources {
		e.decorator("calendarSource", def.Name, calendarSourceArgs(source))
	}
	for _, event := range def.Events {
		e.decorator("event", def.Name, eventArgs(event))
	}
	if def.Notifier != nil {
		e.decorator("notifier", "", quote(def.Notifier.Part))
	}
	if def.Moderation != nil {
		e.decorator("moderation", "", quote(def.Moderation.Part))
	}
	if def.ChannelIdentities != nil {
		e.decorator("channelIdentities", "", "")
	}
	if refs := def.RowReferences; refs != nil {
		e.decorator("references", def.Name, e.rowReferencesArgs(refs))
	}
	if files := def.Attachments; files != nil {
		e.decorator("attachments", def.Name, e.attachmentsArgs(files))
	}
	if block := def.Block; block != nil {
		e.decorator("block", "", "{ content: "+quote(block.Content)+" }")
	}
	if search := def.Searchable; search != nil {
		e.decorator("searchable", def.Name, e.searchableArgs(search))
	}
	if audience := def.Audience; audience != nil {
		e.decorator("audience", def.Name, e.audienceArgs(audience))
	}
	if cls := def.Classification; cls != nil {
		e.decorator("classification", def.Name, e.classificationArgs(cls))
	}
	if def.AccessGrants != nil {
		e.decorator("accessGrants", "", "")
	}
	if def.AccessLog != nil {
		e.decorator("accessLog", "", "")
	}
	if def.ShareLinks != nil {
		e.decorator("shareLinks", "", "")
	}
	if def.Invitations != nil {
		e.decorator("invitations", "", "")
	}
	if mentions := def.Mentions; mentions != nil {
		e.decorator("mentions", def.Name, "{ people: "+e.classValue(mentions.People)+", queue: "+e.classValue(mentions.Queue)+" }")
	}
	if def.Team != nil {
		e.decorator("team", "", "")
	}
	if def.TeamMembers != nil {
		e.decorator("teamMembers", "", "")
	}
	if tenant := def.Tenant; tenant != nil {
		var parts []string
		if tenant.HostField != "" {
			parts = append(parts, "hostField: "+quote(tenant.HostField))
		}
		e.decorator("tenant", "", optionalObject(parts))
	}
	if members := def.TenantMembers; members != nil {
		var parts []string
		if members.Guests {
			parts = append(parts, "guests: true")
		}
		e.decorator("tenantMembers", "", optionalObject(parts))
	}
	if def.TenantScoped {
		e.decorator("tenantScoped", "", "")
	}
	if def.TenantGlobal {
		e.decorator("tenantGlobal", "", "")
	}
	if root := def.ErasureRoot; root != nil {
		var parts []string
		if root.Approval != "" {
			parts = append(parts, "approval: "+quote(root.Approval))
		}
		if root.SettleDelaySeconds != nil {
			parts = append(parts, "settleDelaySeconds: "+strconv.Itoa(*root.SettleDelaySeconds))
		}
		if len(root.RetentionExempt) > 0 {
			entries := make([]string, 0, len(root.RetentionExempt))
			for _, ex := range root.RetentionExempt {
				if len(ex.Anonymize) == 0 {
					entries = append(entries, ex.Table)
				} else {
					fields := make([]string, len(ex.Anonymize))
					for i, f := range ex.Anonymize {
						fields[i] = quote(f)
					}
					entries = append(entries, "{ table: "+ex.Table+", anonymize: ["+strings.Join(fields, ", ")+"] }")
				}
			}
			parts = append(parts, "retentionExempt: ["+strings.Join(entries, ", ")+"]")
		}
		e.decorator("erasureRoot", "", optionalObject(parts))
	}
	if def.Erasure != nil {
		e.decorator("erasure", "", quote(def.Erasure.Part))
	}
	if party := def.Party; party != nil {
		var parts []string
		if party.Title != "" {
			parts = append(parts, "title: "+quote(party.Title))
		}
		e.decorator("party", def.Name, optionalObject(parts))
	}
	if def.Conversations != nil {
		e.decorator("conversations", "", quote(def.Conversations.Part))
	}
	if def.RunRequests != nil {
		e.decorator("runRequests", "", "")
	}
	if len(def.ProviderSlots) > 0 {
		slots := make([]string, 0, len(def.ProviderSlots))
		for _, slot := range slices.Sorted(maps.Keys(def.ProviderSlots)) {
			slots = append(slots, propertyName(slot)+": "+quote(def.ProviderSlots[slot]))
		}
		e.decorator("providers", "", objectLiteral(slots))
	}
}

// decorator writes one class decorator line, `@name<Type>(args)`, with the
// type argument when typeArg is set.
func (e *emitter) decorator(name, typeArg, args string) {
	generic := ""
	if typeArg != "" {
		generic = "<" + typeArg + ">"
	}
	fmt.Fprintf(&e.body, "@%s%s(%s)\n", e.use(name), generic, args)
}

// optionalObject renders an options object, or no argument when it sets
// nothing.
func optionalObject(parts []string) string {
	if len(parts) == 0 {
		return ""
	}
	return objectLiteral(parts)
}

// classValue renders a class a decorator names as a value, importing it
// when another file of the schema declares it. A name the schema declares
// nowhere is written as a string, which the registry reads the same.
func (e *emitter) classValue(name string) string {
	if !e.declares(name) || !identifierPattern.MatchString(name) {
		return quote(name)
	}
	e.recordHeritageImports(name)
	return name
}

// calendarSourceArgs renders @calendarSource's options (D152), in the
// order its shape names them.
func calendarSourceArgs(source ir.CalendarSourceDef) string {
	var parts []string
	text := func(key, value string) {
		if value != "" {
			parts = append(parts, key+": "+quote(value))
		}
	}
	text("name", source.Name)
	text("field", source.Field)
	text("end", source.End)
	if source.Occurrences {
		parts = append(parts, "occurrences: true")
	}
	text("title", source.Title)
	text("kind", source.Kind)
	text("color", source.Color)
	text("owner", source.Owner)
	// permission is the schema's permission of the source (#601).
	text("permission", source.Permission)
	return objectLiteral(parts)
}

// eventArgs renders @event's options (D153).
func eventArgs(event *ir.EventDef) string {
	parts := []string{"kind: " + quote(event.Kind)}
	if len(event.Payload) > 0 {
		parts = append(parts, "payload: "+stringListLiteral(event.Payload))
	}
	for _, opt := range []struct{ key, value string }{
		{"title", event.Title}, {"urgency", event.Urgency}, {"description", event.Description},
	} {
		if opt.value != "" {
			parts = append(parts, opt.key+": "+quote(opt.value))
		}
	}
	if raise := event.Raise; raise != nil {
		options := []string{"on: " + stringListLiteral(raise.On)}
		if len(raise.Fields) > 0 {
			options = append(options, "fields: "+stringListLiteral(raise.Fields))
		}
		if len(raise.When) > 0 {
			options = append(options, "when: "+enqueueConditionsLiteral(raise.When))
		}
		parts = append(parts, "raise: "+objectLiteral(options))
	}
	return objectLiteral(parts)
}

// rowReferencesArgs renders @references's options (D154), or none for
// every option's default.
func (e *emitter) rowReferencesArgs(refs *ir.RowReferencesDef) string {
	var parts []string
	if len(refs.Tables) > 0 {
		tables := make([]string, len(refs.Tables))
		for i, table := range refs.Tables {
			tables[i] = e.classValue(table)
		}
		parts = append(parts, "tables: ["+strings.Join(tables, ", ")+"]")
	}
	if refs.Cleared != "" {
		parts = append(parts, "cleared: "+e.classValue(refs.Cleared))
	}
	if refs.MaxPerRow != 0 {
		parts = append(parts, "maxPerRow: "+strconv.Itoa(refs.MaxPerRow))
	}
	return optionalObject(parts)
}

// attachmentsArgs renders @attachments's options (D154, #933).
func (e *emitter) attachmentsArgs(files *ir.AttachmentsDef) string {
	parts := []string{"released: " + e.classValue(files.Released)}
	for _, opt := range []struct {
		key   string
		value int64
	}{{"maxFileBytes", files.MaxFileBytes}, {"maxRowBytes", files.MaxRowBytes}, {"maxFiles", int64(files.MaxFiles)}} {
		if opt.value != 0 {
			parts = append(parts, opt.key+": "+strconv.FormatInt(opt.value, 10))
		}
	}
	if len(files.MediaTypes) > 0 {
		parts = append(parts, "mediaTypes: "+stringListLiteral(files.MediaTypes))
	}
	if files.VerifyMagicBytes != nil {
		parts = append(parts, fmt.Sprintf("verifyMagicBytes: %t", *files.VerifyMagicBytes))
	}
	if s := files.Sanitize; s != nil {
		var sp []string
		if s.StripExif {
			sp = append(sp, "stripExif: true")
		}
		if s.CanonicalizeMp4 {
			sp = append(sp, "canonicalizeMp4: true")
		}
		if s.RejectSvgScripts != nil {
			sp = append(sp, fmt.Sprintf("rejectSvgScripts: %t", *s.RejectSvgScripts))
		}
		if s.MaxImagePixels != 0 {
			sp = append(sp, "maxImagePixels: "+strconv.FormatInt(s.MaxImagePixels, 10))
		}
		parts = append(parts, "sanitize: "+objectLiteral(sp))
	}
	if d := files.Derivatives; d != nil {
		var dp []string
		if d.Queue != "" {
			dp = append(dp, "queue: "+e.classValue(d.Queue))
		}
		if d.Blurhash {
			dp = append(dp, "blurhash: true")
		}
		if len(d.Thumbnails) > 0 {
			thumbs := make([]string, len(d.Thumbnails))
			for i, thumb := range d.Thumbnails {
				thumbs[i] = objectLiteral([]string{
					"name: " + quote(thumb.Name),
					"maxWidth: " + strconv.Itoa(thumb.MaxWidth),
					"maxHeight: " + strconv.Itoa(thumb.MaxHeight),
					"format: " + quote(thumb.Format),
				})
			}
			dp = append(dp, "thumbnails: ["+strings.Join(thumbs, ", ")+"]")
		}
		parts = append(parts, "derivatives: "+objectLiteral(dp))
	}
	return objectLiteral(parts)
}

// searchableArgs renders @searchable's options (D155): body as a field when
// it holds one, which reads back as the list of it.
func (e *emitter) searchableArgs(search *ir.SearchableDef) string {
	parts := []string{"title: " + quote(search.Title)}
	switch len(search.Body) {
	case 0:
	case 1:
		parts = append(parts, "body: "+quote(search.Body[0]))
	default:
		parts = append(parts, "body: "+stringListLiteral(search.Body))
	}
	if search.Scope != "" {
		parts = append(parts, "scope: "+quote(search.Scope))
	}
	parts = append(parts, "queue: "+e.classValue(search.Queue))
	for _, opt := range []struct {
		key   string
		value *bool
	}{{"comments", search.Comments}, {"attachments", search.Attachments}} {
		if opt.value != nil {
			parts = append(parts, fmt.Sprintf("%s: %t", opt.key, *opt.value))
		}
	}
	return objectLiteral(parts)
}

// audienceArgs renders @audience's options (D156, #1324), or none for every
// option's default: its queue as the class (#734).
func (e *emitter) audienceArgs(audience *ir.AudienceDef) string {
	var parts []string
	for _, opt := range []struct{ key, value string }{
		{"owner", audience.Owner}, {"inheritFrom", audience.InheritFrom}, {"default", audience.Default}, {"agents", audience.Agents},
	} {
		if opt.value != "" {
			parts = append(parts, opt.key+": "+quote(opt.value))
		}
	}
	if audience.Queue != "" {
		parts = append(parts, "queue: "+e.classValue(audience.Queue))
	}
	if len(audience.Levels) > 0 {
		levels := make([]string, len(audience.Levels))
		for i, level := range audience.Levels {
			levels[i] = quote(level)
		}
		parts = append(parts, "levels: ["+strings.Join(levels, ", ")+"]")
	}
	if audience.SharePermission != "" {
		parts = append(parts, "sharePermission: "+quote(audience.SharePermission))
	}
	if len(audience.OperationLevels) > 0 {
		var levels []string
		for _, operation := range slices.Sorted(maps.Keys(audience.OperationLevels)) {
			levels = append(levels, quote(operation)+": "+quote(audience.OperationLevels[operation]))
		}
		parts = append(parts, "operationLevels: "+objectLiteral(levels))
	}
	if audience.Public {
		parts = append(parts, "public: true")
	}
	if audience.Links != "" {
		parts = append(parts, "links: "+e.classValue(audience.Links))
	}
	return optionalObject(parts)
}

// classificationArgs renders @classification's options (#924).
func (e *emitter) classificationArgs(cls *ir.ClassificationDef) string {
	parts := []string{"policy: " + e.classValue(cls.Policy)}
	if cls.Field != "" {
		parts = append(parts, "field: "+quote(cls.Field))
	}
	if cls.Level != "" {
		parts = append(parts, "level: "+quote(cls.Level))
	}
	if cls.Monotonic {
		parts = append(parts, "monotonic: true")
	}
	if cls.OverridePermission != "" {
		parts = append(parts, "overridePermission: "+quote(cls.OverridePermission))
	}
	return objectLiteral(parts)
}

// tableFeatureClassRefs returns the classes def's feature declarations
// name as values, which must be declared before it: the tables its
// references keep to, the queues its references, attachments and search
// enqueue on.
func tableFeatureClassRefs(def *ir.TypeDef) []string {
	var refs []string
	if r := def.RowReferences; r != nil {
		refs = append(refs, r.Tables...)
		if r.Cleared != "" {
			refs = append(refs, r.Cleared)
		}
	}
	if def.Attachments != nil {
		refs = append(refs, def.Attachments.Released)
		if def.Attachments.Derivatives != nil && def.Attachments.Derivatives.Queue != "" {
			refs = append(refs, def.Attachments.Derivatives.Queue)
		}
	}
	if def.Searchable != nil {
		refs = append(refs, def.Searchable.Queue)
	}
	if def.Audience != nil && def.Audience.Queue != "" {
		refs = append(refs, def.Audience.Queue)
	}
	if def.Audience != nil && def.Audience.Links != "" {
		refs = append(refs, def.Audience.Links)
	}
	if def.Mentions != nil {
		refs = append(refs, def.Mentions.People, def.Mentions.Queue)
	}
	return refs
}
