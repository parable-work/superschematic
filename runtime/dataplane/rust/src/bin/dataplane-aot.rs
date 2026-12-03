//! Ahead-of-time native `.o` / `.a` / C99 header compiler for superschematic
//! Schema IR and `sqlgen` Arrow projection schemas using `cranelift-object`.
//!
//! Emits relocatable native object files (host or cross-compiled targets such
//! as `x86_64-unknown-linux-gnu` and `aarch64-unknown-linux-gnu`) for W^X-strict
//! and distroless deployments that disallow runtime JIT pages.

use std::env;
use std::fmt::Write as _;
use std::fs;
use std::path::{Path, PathBuf};
use std::process;

use serde_json::json;
use superschematic_dataplane_jit::{
    ArrowProjectionDocument, CompileOptions, DataplaneEngine, SchemaDocument, TypePlan,
    DEFAULT_METADATA_KEY_PREFIX,
};

struct CliArgs {
    ir_path: Option<PathBuf>,
    type_name: Option<String>,
    arrow_path: Option<PathBuf>,
    metadata_prefix: Option<String>,
    output_obj: Option<PathBuf>,
    output_archive: Option<PathBuf>,
    output_header: Option<PathBuf>,
    emit_clif: Option<PathBuf>,
    target: Option<String>,
    opt_level: &'static str,
    json_stdout: bool,
}

fn usage() -> &'static str {
    "Usage:\n  superschematic-dataplane-aot (--ir <schema.json> --type <Name> | --arrow <proj.arrow.json> [--metadata-prefix <prefix>]) --output <out.o> [options]\n\nOptions:\n  --output <path.o>          Required path for emitted native object file\n  --archive <path.a>         Optional deterministic Unix static archive wrapping the .o\n  --header <path.h>          Optional generated C99 header declaring emitted symbols\n  --emit-clif <path.clif>    Optional path to dump Cranelift CLIF IR\n  --target <triple>          Target triple (e.g. x86_64-unknown-linux-gnu, aarch64-unknown-linux-gnu)\n  --opt-level <level>        none | speed (default) | speed_and_size\n  --json                     Print structured JSON manifest to stdout\n  -h, --help                 Show this help"
}

fn parse_args() -> Result<CliArgs, String> {
    let mut args = env::args().skip(1);
    let mut cli = CliArgs {
        ir_path: None,
        type_name: None,
        arrow_path: None,
        metadata_prefix: None,
        output_obj: None,
        output_archive: None,
        output_header: None,
        emit_clif: None,
        target: None,
        opt_level: "speed",
        json_stdout: false,
    };

    while let Some(flag) = args.next() {
        let next_val =
            |flag: &str, iter: &mut dyn Iterator<Item = String>| -> Result<String, String> {
                iter.next()
                    .ok_or_else(|| format!("missing value for {flag}"))
            };
        match flag.as_str() {
            "-h" | "--help" => {
                println!("{}", usage());
                process::exit(0);
            }
            "--ir" => cli.ir_path = Some(PathBuf::from(next_val("--ir", &mut args)?)),
            "--type" => cli.type_name = Some(next_val("--type", &mut args)?),
            "--arrow" => cli.arrow_path = Some(PathBuf::from(next_val("--arrow", &mut args)?)),
            "--metadata-prefix" => {
                cli.metadata_prefix = Some(next_val("--metadata-prefix", &mut args)?);
            }
            "--output" | "-o" => {
                cli.output_obj = Some(PathBuf::from(next_val("--output", &mut args)?));
            }
            "--archive" => {
                cli.output_archive = Some(PathBuf::from(next_val("--archive", &mut args)?));
            }
            "--header" => {
                cli.output_header = Some(PathBuf::from(next_val("--header", &mut args)?));
            }
            "--emit-clif" => {
                cli.emit_clif = Some(PathBuf::from(next_val("--emit-clif", &mut args)?));
            }
            "--target" => cli.target = Some(next_val("--target", &mut args)?),
            "--opt-level" => {
                let raw = next_val("--opt-level", &mut args)?;
                cli.opt_level = match raw.as_str() {
                    "none" => "none",
                    "speed" => "speed",
                    "speed_and_size" => "speed_and_size",
                    other => {
                        return Err(format!(
                        "invalid --opt-level {other:?} (expected none, speed, or speed_and_size)"
                    ))
                    }
                };
            }
            "--json" => cli.json_stdout = true,
            other => return Err(format!("unknown argument: {other}\n\n{}", usage())),
        }
    }

    if cli.ir_path.is_some() && cli.arrow_path.is_some() {
        return Err("specify either --ir or --arrow, not both".to_owned());
    }
    if cli.ir_path.is_none() && cli.arrow_path.is_none() {
        return Err(format!("either --ir or --arrow is required\n\n{}", usage()));
    }
    if cli.ir_path.is_some() && cli.type_name.is_none() {
        return Err("--type <Name> is required when using --ir".to_owned());
    }
    if cli.output_obj.is_none() {
        return Err(format!("--output <out.o> is required\n\n{}", usage()));
    }
    Ok(cli)
}

fn write_file_creating_parents(path: &Path, data: &[u8]) -> Result<(), String> {
    if let Some(parent) = path.parent() {
        if !parent.as_os_str().is_empty() {
            fs::create_dir_all(parent)
                .map_err(|e| format!("create directory {}: {e}", parent.display()))?;
        }
    }
    fs::write(path, data).map_err(|e| format!("write {}: {e}", path.display()))
}

/// Encodes a deterministic POSIX `ar` static archive (`!<arch>\n`) containing a
/// single relocatable `.o` member with zeroed timestamp/uid/gid metadata.
fn build_unix_archive(member_name: &str, obj_bytes: &[u8]) -> Vec<u8> {
    // Classic 16-byte POSIX ar member name field (`name/` truncated to 15 chars).
    let mut name_field = String::with_capacity(16);
    for ch in member_name.chars().take(15) {
        if ch.is_ascii_graphic() && ch != '/' {
            name_field.push(ch);
        }
    }
    if name_field.is_empty() {
        name_field.push_str("module.o");
    }
    name_field.push('/');
    while name_field.len() < 16 {
        name_field.push(' ');
    }

    let size_str = obj_bytes.len().to_string();
    let header = format!("{name_field:<16}0           0     0     100644  {size_str:<10}`\n");
    debug_assert_eq!(header.len(), 60);

    let pad = obj_bytes.len() % 2;
    let mut out = Vec::with_capacity(8 + 60 + obj_bytes.len() + pad);
    out.extend_from_slice(b"!<arch>\n");
    out.extend_from_slice(header.as_bytes());
    out.extend_from_slice(obj_bytes);
    if pad == 1 {
        out.push(b'\n');
    }
    out
}

fn render_aot_header(
    type_name: &str,
    schema_hash: &str,
    target_triple: &str,
    dispatch_symbol: &str,
    decode_row_symbol: &str,
    nested_symbols: &[String],
) -> String {
    let guard = format!(
        "SUPERSCHEMATIC_AOT_{}_H",
        schema_hash[..16].to_ascii_uppercase()
    );
    let mut out = String::new();
    let _ = writeln!(
        out,
        "/* Generated by superschematic-dataplane-aot. DO NOT EDIT. */"
    );
    let _ = writeln!(
        out,
        "/* Type: {type_name} | Target: {target_triple} | Hash: {schema_hash} */"
    );
    let _ = writeln!(out, "#ifndef {guard}");
    let _ = writeln!(out, "#define {guard}\n");
    let _ = writeln!(out, "#include <stddef.h>");
    let _ = writeln!(out, "#include <stdint.h>\n");
    let _ = writeln!(out, "#ifdef __cplusplus");
    let _ = writeln!(out, "extern \"C\" {{");
    let _ = writeln!(out, "#endif\n");
    let _ = writeln!(
        out,
        "/* Native Cranelift SWAR field-key dispatcher: returns dense field index or -1. */"
    );
    let _ = writeln!(
        out,
        "int32_t {dispatch_symbol}(const uint8_t *key_ptr, size_t key_len);\n"
    );
    let _ = writeln!(
        out,
        "/* Native Cranelift streaming row kernel (ctx_ptr is an opaque DecodeContext*). */"
    );
    let _ = writeln!(
        out,
        "int32_t {decode_row_symbol}(const uint8_t *input_ptr, size_t input_len, void *ctx_ptr);\n"
    );
    if !nested_symbols.is_empty() {
        let _ = writeln!(
            out,
            "/* Nested embedded-struct SWAR field-key dispatchers. */"
        );
        for sym in nested_symbols {
            let _ = writeln!(
                out,
                "int32_t {sym}(const uint8_t *key_ptr, size_t key_len);"
            );
        }
        out.push('\n');
    }
    let _ = writeln!(out, "#ifdef __cplusplus");
    let _ = writeln!(out, "}}");
    let _ = writeln!(out, "#endif\n");
    let _ = writeln!(out, "#endif /* {guard} */");
    out
}

fn run() -> Result<(), String> {
    let cli = parse_args()?;
    let plan = if let Some(ir_path) = &cli.ir_path {
        let raw =
            fs::read_to_string(ir_path).map_err(|e| format!("read {}: {e}", ir_path.display()))?;
        let doc: SchemaDocument = serde_json::from_str(&raw)
            .map_err(|e| format!("parse schema IR {}: {e}", ir_path.display()))?;
        let type_name = cli.type_name.as_deref().unwrap_or_default();
        TypePlan::from_ir_schema(&doc, type_name).map_err(|e| e.to_string())?
    } else {
        let arrow_path = cli.arrow_path.as_ref().unwrap();
        let raw = fs::read_to_string(arrow_path)
            .map_err(|e| format!("read {}: {e}", arrow_path.display()))?;
        let doc: ArrowProjectionDocument = serde_json::from_str(&raw)
            .map_err(|e| format!("parse Arrow projection {}: {e}", arrow_path.display()))?;
        let prefix = cli
            .metadata_prefix
            .as_deref()
            .unwrap_or(DEFAULT_METADATA_KEY_PREFIX);
        TypePlan::from_arrow_projection(&doc, prefix).map_err(|e| e.to_string())?
    };

    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: cli.opt_level,
        verify_ir: true,
        capture_clif: cli.emit_clif.is_some(),
    });
    let artifact = engine
        .emit_object(&plan, cli.target.as_deref())
        .map_err(|e| e.to_string())?;

    let obj_path = cli.output_obj.as_ref().unwrap();
    write_file_creating_parents(obj_path, &artifact.object_bytes)?;

    if let Some(archive_path) = &cli.output_archive {
        let member_name = obj_path
            .file_name()
            .and_then(|n| n.to_str())
            .unwrap_or("module.o");
        let archive_bytes = build_unix_archive(member_name, &artifact.object_bytes);
        write_file_creating_parents(archive_path, &archive_bytes)?;
    }

    let schema_hash = plan.hash.to_hex();
    if let Some(header_path) = &cli.output_header {
        let header = render_aot_header(
            &plan.name,
            &schema_hash,
            &artifact.target_triple,
            &artifact.dispatch_symbol,
            &artifact.decode_row_symbol,
            &artifact.nested_dispatch_symbols,
        );
        write_file_creating_parents(header_path, header.as_bytes())?;
    }

    if let Some(clif_path) = &cli.emit_clif {
        write_file_creating_parents(clif_path, artifact.clif_ir.as_bytes())?;
    }

    if cli.json_stdout {
        let manifest = json!({
            "type": plan.name,
            "schemaHash": schema_hash,
            "target": artifact.target_triple,
            "objectBytes": artifact.object_bytes.len(),
            "dispatchSymbol": artifact.dispatch_symbol,
            "decodeRowSymbol": artifact.decode_row_symbol,
            "nestedDispatchSymbols": artifact.nested_dispatch_symbols,
        });
        println!("{manifest}");
    }
    Ok(())
}

fn main() {
    if let Err(err) = run() {
        eprintln!("superschematic-dataplane-aot: {err}");
        process::exit(1);
    }
}
