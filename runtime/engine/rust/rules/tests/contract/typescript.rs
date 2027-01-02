//! Generate the contract in the same test as its JSON vectors. The published
//! packages must work independently, including their declaration files.
//! This reads only the serde forms the core uses. Reject an unfamiliar form
//! until both its generated type and the vectors describe it.

use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write;
use std::fs;
use std::path::Path;

use heck::{ToLowerCamelCase, ToSnakeCase};
use syn::{Attribute, Fields, GenericArgument, Item, LitStr, PathArguments, Type};

#[derive(Default)]
struct Serde {
    rename: Option<String>,
    rename_all: Option<String>,
    rename_fields: Option<String>,
    tag: Option<String>,
    default: bool,
    omitted: bool,
}

fn serde(attrs: &[Attribute]) -> Serde {
    let mut s = Serde::default();
    for attr in attrs.iter().filter(|a| a.path().is_ident("serde")) {
        attr.parse_nested_meta(|meta| {
            let text = || Ok::<_, syn::Error>(meta.value()?.parse::<LitStr>()?.value());
            match meta.path.require_ident()?.to_string().as_str() {
                "rename" => s.rename = Some(text()?),
                "rename_all" => s.rename_all = Some(text()?),
                "rename_all_fields" => s.rename_fields = Some(text()?),
                "tag" => s.tag = Some(text()?),
                "default" => {
                    s.default = true;
                    if meta.input.peek(syn::Token![=]) {
                        text()?;
                    }
                }
                "skip_serializing_if" => {
                    s.omitted = true;
                    text()?;
                }
                "transparent" => {}
                "deserialize_with" => assert_eq!(text()?, "given"),
                _ => return Err(meta.error("unhandled contract attribute")),
            }
            Ok(())
        })
        .unwrap();
    }
    s
}

fn renamed(ident: &syn::Ident, rename: Option<String>, case: &Option<String>) -> String {
    let name = ident.to_string();
    rename.unwrap_or_else(|| match case.as_deref() {
        Some("camelCase") => name.to_lower_camel_case(),
        Some("snake_case") => name.to_snake_case(),
        None => name,
        Some(other) => panic!("unknown contract naming convention {other}"),
    })
}

fn public_name(name: &str) -> &str {
    match name {
        "DecisionReceiptRecord" => "DecisionReceipt",
        _ => name,
    }
}

// Carry the first paragraph of the Rust documentation into editor hovers.
fn docs(attrs: &[Attribute], indent: &str) -> String {
    let mut lines = Vec::new();
    for attr in attrs.iter().filter(|a| a.path().is_ident("doc")) {
        let syn::Meta::NameValue(meta) = &attr.meta else {
            continue;
        };
        let syn::Expr::Lit(lit) = &meta.value else {
            continue;
        };
        let syn::Lit::Str(s) = &lit.lit else { continue };
        let line = s.value();
        if line.trim().is_empty() {
            break;
        }
        lines.push(line.trim().replace("*/", "* /"));
    }
    if lines.is_empty() {
        return String::new();
    }
    format!(
        "{indent}/**\n{indent} * {}\n{indent} */\n",
        lines.join(&format!("\n{indent} * "))
    )
}

// Follow the types reachable from each package's contract roots. The handler
// accepts mutable documents and store values. The two core hosts expose the
// same read-only JSON types.
struct Types {
    handler: bool,
    pending: BTreeSet<String>,
}

impl Types {
    fn readonly(&self) -> &'static str {
        if self.handler {
            ""
        } else {
            "readonly "
        }
    }

    fn ty(&mut self, ty: &Type, omit_none: bool) -> String {
        let Type::Path(path) = ty else {
            panic!("expected a named type")
        };
        let part = path.path.segments.last().unwrap();
        let name = part.ident.to_string();
        let args: Vec<_> = match &part.arguments {
            PathArguments::None => vec![],
            PathArguments::AngleBracketed(g) => g
                .args
                .iter()
                .map(|a| {
                    let GenericArgument::Type(t) = a else {
                        panic!("unsupported {name} argument")
                    };
                    self.ty(t, false)
                })
                .collect(),
            _ => panic!("unsupported {name} arguments"),
        };
        match (name.as_str(), args.as_slice()) {
            ("String", []) => "string".into(),
            ("bool", []) => "boolean".into(),
            ("i64" | "u16" | "u32" | "u64" | "usize", []) => "number".into(),
            ("Value", []) => "unknown".into(),
            ("Option", [inner]) if !omit_none && inner != "unknown" => format!("{inner} | null"),
            ("Option" | "Box", [inner]) => inner.clone(),
            // The optional lookup index is skipped by serde.
            ("Vec" | "IndexedReads", [inner]) => format!("{}{inner}[]", self.readonly()),
            ("Map" | "BTreeMap", [key, value]) if key == "string" => {
                if !self.handler {
                    format!("Readonly<Record<string, {value}>>")
                } else if value == "unknown" {
                    "JsonObject".into()
                } else {
                    format!("Record<string, {value}>")
                }
            }
            (_, []) => {
                let name = public_name(&name);
                self.pending.insert(name.into());
                name.to_owned()
            }
            _ => panic!("unhandled generic type {name}"),
        }
    }

    fn field(&mut self, owner: &str, field: &syn::Field, case: &Option<String>) -> String {
        let attr = serde(&field.attrs);
        let name = renamed(field.ident.as_ref().unwrap(), attr.rename, case);
        // Input defaults are optional. Keep the API's required update patch
        // and the always-emitted output fields required on the host.
        let required = matches!(owner, "ChangeSet" | "LinkedRows" | "Signal")
            || (owner == "update" && name == "patch");
        let optional = if attr.omitted || (attr.default && !required) {
            "?"
        } else {
            ""
        };
        // Preserve the public nullable actor and the handler's open error
        // codes, queue action names and untyped store values.
        let ty = match (self.handler, owner, name.as_str()) {
            (true, "Refusal", "code") | (true, "RowChange", "write") => "string".into(),
            (true, "SubRow" | "SharedRow", "values") => return "values: unknown".into(),
            _ => self.ty(&field.ty, attr.omitted && name != "actingForId"),
        };
        format!("{}{name}{optional}: {ty}", self.readonly())
    }

    fn variant(&mut self, v: &syn::Variant, attr: &Serde) -> String {
        let name = renamed(&v.ident, serde(&v.attrs).rename, &attr.rename_all);
        let r = self.readonly();
        match (&attr.tag, &v.fields) {
            (None, Fields::Unit) => format!("'{name}'"),
            (None, Fields::Unnamed(f)) if f.unnamed.len() == 1 => {
                format!("{{ {r}{name}: {} }}", self.ty(&f.unnamed[0].ty, false))
            }
            (Some(tag), Fields::Unit | Fields::Named(_)) => {
                let mut fields = vec![format!("{r}{tag}: '{name}'")];
                fields.extend(
                    v.fields
                        .iter()
                        .map(|f| self.field(&name, f, &attr.rename_fields)),
                );
                format!("{{ {} }}", fields.join("; "))
            }
            _ => panic!("unhandled contract variant {name}"),
        }
    }

    fn declaration(&mut self, name: &str, item: &Item) -> String {
        match item {
            Item::Struct(s) => {
                let attr = serde(&s.attrs);
                let doc = docs(&s.attrs, "");
                if let Fields::Unnamed(f) = &s.fields {
                    assert_eq!(f.unnamed.len(), 1);
                    return format!(
                        "{doc}export type {name} = {};\n",
                        self.ty(&f.unnamed[0].ty, false)
                    );
                }
                let mut out = format!("{doc}export interface {name} {{\n");
                for field in &s.fields {
                    out.push_str(&docs(&field.attrs, "  "));
                    writeln!(out, "  {};", self.field(name, field, &attr.rename_all)).unwrap();
                }
                out + "}\n"
            }
            Item::Enum(e) => {
                let attr = serde(&e.attrs);
                let variants: Vec<_> = e.variants.iter().map(|v| self.variant(v, &attr)).collect();
                let doc = docs(&e.attrs, "");
                format!(
                    "{doc}export type {name} =\n  | {};\n",
                    variants.join("\n  | ")
                )
            }
            _ => unreachable!(),
        }
    }

    fn emit(&mut self, items: &BTreeMap<String, Item>) -> String {
        let mut emitted = BTreeMap::new();
        while let Some(name) = self.pending.pop_first() {
            if !emitted.contains_key(&name) {
                let item = items
                    .get(&name)
                    .unwrap_or_else(|| panic!("missing Rust type {name}"));
                emitted.insert(name.clone(), self.declaration(&name, item));
            }
        }
        let mut file = "// Generated from superschematic-rules by tests/contract_vectors.rs. DO NOT EDIT.\n\
                        // UPDATE_RULES_CONTRACT=1 cargo test -p superschematic-rules --test contract_vectors\n".to_owned();
        if self.handler {
            file.push_str("import type { JsonObject } from './contract.js';\n");
        }
        for decl in emitted.values() {
            file.push('\n');
            file.push_str(decl);
        }
        file
    }
}

fn check(path: &Path, source: &str) {
    if std::env::var("UPDATE_RULES_CONTRACT").as_deref() == Ok("1") {
        fs::write(path, source).unwrap();
    } else {
        assert!(
            fs::read_to_string(path).unwrap_or_default() == source,
            "{} is stale. Run UPDATE_RULES_CONTRACT=1 cargo test -p superschematic-rules --test contract_vectors",
            path.display()
        );
    }
}

#[test]
fn typescript_contracts_are_current() {
    let root = Path::new(env!("CARGO_MANIFEST_DIR"));
    let runtime = root.join("../../..");
    let mut items = BTreeMap::new();
    for module in ["changes", "command", "core", "reads", "refusal", "spec"] {
        let path = root.join(format!("src/{module}.rs"));
        for item in syn::parse_file(&fs::read_to_string(path).unwrap())
            .unwrap()
            .items
        {
            let name = match &item {
                Item::Struct(s) => &s.ident,
                Item::Enum(e) => &e.ident,
                _ => continue,
            };
            items.insert(public_name(&name.to_string()).to_owned(), item);
        }
    }
    let core = Types {
        handler: false,
        pending: super::contract()
            .keys()
            .map(|k| k.strip_prefix("Core").unwrap().to_owned())
            .collect(),
    }
    .emit(&items);
    for host in ["rules", "http"] {
        check(
            &runtime.join(format!("{host}/typescript/src/core-contract.ts")),
            &core,
        );
    }
    let handler = Types {
        handler: true,
        pending: [
            "Caller",
            "Refusal",
            "RowChange",
            "SubRow",
            "SharedRow",
            "SubRowChange",
            "SharedRowChange",
        ]
        .into_iter()
        .map(str::to_owned)
        .collect(),
    }
    .emit(&items);
    check(
        &runtime.join("rules-handler/typescript/src/core-contract.ts"),
        &handler,
    );
}

#[test]
fn formula_evaluator_is_current() {
    let runtime = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..");
    let source =
        fs::read_to_string(runtime.join("http/typescript/src/formula-evaluation.ts")).unwrap();
    let copy = format!("// Generated from runtime/http/typescript/src/formula-evaluation.ts. DO NOT EDIT.\n{source}");
    check(
        &runtime.join("rules-handler/typescript/src/formula-evaluation.ts"),
        &copy,
    );
}
