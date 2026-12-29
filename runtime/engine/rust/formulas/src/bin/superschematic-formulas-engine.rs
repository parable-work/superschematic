//! Makes the engine every evaluator runs, `engine/quickjs.wasm`, from the
//! module quickjs-wasi 3.6.2 ships (#1314):
//!
//! ```sh
//! cargo run -p superschematic-formulas --features engine-tool --bin superschematic-formulas-engine -- \
//!   ../../formulas/typescript/node_modules/quickjs-wasi/quickjs.wasm [--check]
//! ```
//!
//! It writes the crate's copy, the TypeScript package's and the Go
//! module's, or with `--check` says whether they are what it would write.
//! QuickJS itself is left as it is. What the tool adds makes a call end
//! alike on every host:
//!
//! - **Steps**, an exported global a host sets before a call. Every
//!   function entered and every turn of a loop takes one, and a bulk copy
//!   one for each 32 bytes; past none left the engine stops.
//! - **Stack**, an exported global of the bytes of the host's stack a call
//!   may take, as the tool reckons a function's frame. Every function that
//!   may be entered again before it returns takes its share and gives it
//!   back, so the engine stops at one depth whatever stack a host has.
//! - **Low**, an exported global of the lowest address the engine's own
//!   stack has reached, so a host puts back what a call may have written
//!   and no more.
//! - **A bound on the memory**, which a module without one leaves to the
//!   host.
//! - **The prelude**, `src/prelude.js`, as a custom section, so that every
//!   host runs the one text.

use std::path::Path;
use std::process::ExitCode;

use sha2::{Digest, Sha256};
use wasm_encoder::{
    CodeSection, ConstExpr, CustomSection, ExportKind, ExportSection, Function, GlobalSection,
    GlobalType, Instruction, MemorySection, MemoryType, Module, RawSection, ValType,
};
use wasmparser::{
    BlockType, ExternalKind, FuncType, FunctionBody, Operator, Parser, Payload, Validator,
};

type Fallible<T> = Result<T, Box<dyn std::error::Error>>;

/// The module quickjs-wasi 3.6.2 ships.
const SOURCE_SHA256: &str = "d4c9375f2b1ca4dc95f72c8aa2982a7a9951ac8011490d79c6582df732b4bbd9";
const PRELUDE: &str = include_str!("../prelude.js");
const CRATE: &str = env!("CARGO_MANIFEST_DIR");
/// The most memory the engine grows to, in pages of 64 KiB: 128 MiB.
const MAX_PAGES: u64 = 2048;
/// A bulk copy's bytes for one step, as a shift.
const BULK_SHIFT: i64 = 5;
/// A function's frame as the tool reckons it, in bytes: what a call takes
/// whatever the function, and what each of its parameters and locals takes
/// in a compiler that keeps them all in memory. It is above what V8, JSC
/// and Cranelift take, whose hosts have half as much stack again as the
/// share a call is given. wazero's stack is on Go's heap and grows past it.
const FRAME: u32 = 256;
const SLOT: u32 = 8;
/// The globals added, after the engine's one, its own stack's pointer.
const POINTER: u32 = 0;
const STEPS: u32 = 1;
const STACK: u32 = 2;
const LOW: u32 = 3;

fn main() -> ExitCode {
    match run() {
        Ok(said) => {
            println!("{said}");
            ExitCode::SUCCESS
        }
        Err(error) => {
            eprintln!("superschematic-formulas-engine: {error}");
            ExitCode::FAILURE
        }
    }
}

fn run() -> Fallible<String> {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let check = args.iter().any(|arg| arg == "--check");
    let source = args
        .iter()
        .find(|arg| !arg.starts_with("--"))
        .ok_or("name quickjs-wasi's quickjs.wasm")?;
    let bytes = std::fs::read(source)?;
    let digest: String = Sha256::digest(&bytes)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect();
    if digest != SOURCE_SHA256 {
        return Err(format!("{source} is not quickjs-wasi 3.6.2's engine: its SHA-256 is {digest}, not {SOURCE_SHA256}").into());
    }
    let made = instrument(&bytes)?;
    let copies = [
        Path::new(CRATE).join("engine/quickjs.wasm"),
        Path::new(CRATE).join("../../../formulas/typescript/engine/quickjs.wasm"),
        Path::new(CRATE).join("../../../formulas/go/engine/quickjs.wasm"),
    ];
    for copy in &copies {
        if check {
            if std::fs::read(copy)? != made {
                return Err(format!(
                    "{} is not what this tool makes: run it without --check",
                    copy.display()
                )
                .into());
            }
        } else {
            std::fs::create_dir_all(copy.parent().ok_or("a copy has a directory")?)?;
            std::fs::write(copy, &made)?;
        }
    }
    Ok(format!(
        "{} bytes of engine {}",
        made.len(),
        if check { "checked" } else { "written" }
    ))
}

/// What the module says of its functions, read before any is rewritten.
#[derive(Default)]
struct Read {
    types: Vec<FuncType>,
    /// Each function's type, the imports' first.
    functions: Vec<u32>,
    imported: usize,
    /// The functions a table holds, which an indirect call may reach.
    held: Vec<u32>,
    /// Whether each function may be entered again before it returns.
    again: Vec<bool>,
}

fn instrument(bytes: &[u8]) -> Fallible<Vec<u8>> {
    let read = survey(bytes)?;
    let mut out = Module::new();
    let mut code = CodeSection::new();
    let mut at = read.imported;
    for payload in Parser::new(0).parse_all(bytes) {
        match payload? {
            Payload::MemorySection(section) => {
                let memory = section
                    .into_iter()
                    .next()
                    .ok_or("the engine has a memory")??;
                let mut bounded = MemorySection::new();
                bounded.memory(MemoryType {
                    minimum: memory.initial,
                    maximum: Some(MAX_PAGES),
                    memory64: false,
                    shared: false,
                    page_size_log2: None,
                });
                out.section(&bounded);
            }
            Payload::GlobalSection(section) => {
                let mut globals = GlobalSection::new();
                for global in section {
                    let mut value = global?.init_expr.get_operators_reader();
                    let Operator::I32Const { value } = value.read()? else {
                        return Err("the engine's globals are i32 constants".into());
                    };
                    globals.global(mutable(ValType::I32), &ConstExpr::i32_const(value));
                }
                if globals.len() != STEPS {
                    return Err(
                        format!("the engine has {} globals, not {STEPS}", globals.len()).into(),
                    );
                }
                globals.global(mutable(ValType::I64), &ConstExpr::i64_const(0));
                globals.global(mutable(ValType::I32), &ConstExpr::i32_const(0));
                globals.global(mutable(ValType::I32), &ConstExpr::i32_const(0));
                out.section(&globals);
            }
            Payload::ExportSection(section) => {
                let mut exports = ExportSection::new();
                for export in section {
                    let export = export?;
                    let kind = match export.kind {
                        ExternalKind::Func => ExportKind::Func,
                        ExternalKind::Table => ExportKind::Table,
                        ExternalKind::Memory => ExportKind::Memory,
                        ExternalKind::Global => ExportKind::Global,
                        other => return Err(format!("the engine exports a {other:?}").into()),
                    };
                    exports.export(export.name, kind, export.index);
                }
                exports.export("steps", ExportKind::Global, STEPS);
                exports.export("stack", ExportKind::Global, STACK);
                exports.export("low", ExportKind::Global, LOW);
                out.section(&exports);
            }
            Payload::CodeSectionEntry(body) => {
                let kind = &read.types[read.functions[at] as usize];
                code.function(&rewritten(bytes, &body, kind, read.again[at])?);
                at += 1;
                if at == read.functions.len() {
                    out.section(&code);
                }
            }
            Payload::CustomSection(_)
            | Payload::Version { .. }
            | Payload::CodeSectionStart { .. }
            | Payload::End(_) => {}
            other => {
                if let Some((id, range)) = other.as_section() {
                    out.section(&RawSection {
                        id,
                        data: slice(bytes, &range)?,
                    });
                }
            }
        }
    }
    out.section(&CustomSection {
        name: "superschematic.prelude".into(),
        data: PRELUDE.as_bytes().into(),
    });
    let made = out.finish();
    Validator::new().validate_all(&made)?;
    Ok(made)
}

fn mutable(val_type: ValType) -> GlobalType {
    GlobalType {
        val_type,
        mutable: true,
        shared: false,
    }
}

fn value_type(ty: wasmparser::ValType) -> Fallible<ValType> {
    match ty {
        wasmparser::ValType::I32 => Ok(ValType::I32),
        wasmparser::ValType::I64 => Ok(ValType::I64),
        wasmparser::ValType::F32 => Ok(ValType::F32),
        wasmparser::ValType::F64 => Ok(ValType::F64),
        other => Err(format!("the engine holds a value of type {other}").into()),
    }
}

fn slice<'b>(bytes: &'b [u8], range: &std::ops::Range<u64>) -> Fallible<&'b [u8]> {
    Ok(&bytes[usize::try_from(range.start)?..usize::try_from(range.end)?])
}

// survey reads the module's functions and finds those of a cycle of calls:
// a call through a table may reach every function of its type a table holds.
fn survey(bytes: &[u8]) -> Fallible<Read> {
    let mut read = Read::default();
    let mut calls: Vec<(Vec<u32>, Vec<u32>)> = Vec::new();
    for payload in Parser::new(0).parse_all(bytes) {
        match payload? {
            Payload::TypeSection(section) => {
                for kind in section.into_iter_err_on_gc_types() {
                    read.types.push(kind?);
                }
            }
            Payload::ImportSection(section) => {
                for import in section.into_imports() {
                    if let wasmparser::TypeRef::Func(kind) = import?.ty {
                        read.functions.push(kind);
                    }
                }
                read.imported = read.functions.len();
            }
            Payload::FunctionSection(section) => {
                for kind in section {
                    read.functions.push(kind?);
                }
            }
            Payload::ElementSection(section) => {
                for element in section {
                    let wasmparser::ElementItems::Functions(items) = element?.items else {
                        return Err("the engine's tables hold functions by number".into());
                    };
                    for item in items {
                        read.held.push(item?);
                    }
                }
            }
            Payload::StartSection { .. } => return Err("the engine has no start function".into()),
            Payload::CodeSectionEntry(body) => calls.push(calls_of(&body)?),
            _ => {}
        }
    }
    let of = |function: usize| -> Vec<usize> {
        let Some(at) = function.checked_sub(read.imported) else {
            return Vec::new();
        };
        let (direct, through) = &calls[at];
        let mut reached: Vec<usize> = direct.iter().map(|index| *index as usize).collect();
        for kind in through {
            let wanted = &read.types[*kind as usize];
            let held = read.held.iter().map(|index| *index as usize);
            reached.extend(
                held.filter(|index| &read.types[read.functions[*index] as usize] == wanted),
            );
        }
        reached.sort_unstable();
        reached.dedup();
        reached
    };
    let edges: Vec<Vec<usize>> = (0..read.functions.len()).map(of).collect();
    read.again = in_cycles(&edges);
    Ok(read)
}

// calls_of is the functions a body calls by number and the types it calls
// through a table, each once.
fn calls_of(body: &FunctionBody<'_>) -> Fallible<(Vec<u32>, Vec<u32>)> {
    let (mut direct, mut through) = (Vec::new(), Vec::new());
    for operator in body.get_operators_reader()? {
        match operator? {
            Operator::Call { function_index } => direct.push(function_index),
            Operator::CallIndirect { type_index, .. } => through.push(type_index),
            Operator::ReturnCall { .. }
            | Operator::ReturnCallIndirect { .. }
            | Operator::CallRef { .. }
            | Operator::TableSet { .. }
            | Operator::TableGrow { .. }
            | Operator::TableCopy { .. }
            | Operator::TableInit { .. }
            | Operator::TableFill { .. }
            | Operator::MemoryInit { .. } => {
                return Err("the engine holds an operation this tool does not count".into());
            }
            _ => {}
        }
    }
    for found in [&mut direct, &mut through] {
        found.sort_unstable();
        found.dedup();
    }
    Ok((direct, through))
}

// in_cycles says of each node whether a path leads from it back to it:
// Tarjan's strongly connected components, with the walk's stack on the heap.
fn in_cycles(edges: &[Vec<usize>]) -> Vec<bool> {
    const NEW: usize = usize::MAX;
    let (mut index, mut low) = (vec![NEW; edges.len()], vec![0; edges.len()]);
    let (mut on, mut out) = (vec![false; edges.len()], vec![false; edges.len()]);
    let mut open = Vec::new();
    let mut next = 0;
    for root in 0..edges.len() {
        if index[root] != NEW {
            continue;
        }
        let mut walk = vec![(root, 0_usize)];
        while let Some((node, taken)) = walk.pop() {
            if taken == 0 {
                index[node] = next;
                low[node] = next;
                next += 1;
                open.push(node);
                on[node] = true;
            }
            if let Some(&to) = edges[node].get(taken) {
                walk.push((node, taken + 1));
                if index[to] == NEW {
                    walk.push((to, 0));
                } else if on[to] {
                    low[node] = low[node].min(low[to]);
                }
                continue;
            }
            if let Some(&(parent, _)) = walk.last() {
                low[parent] = low[parent].min(low[node]);
            }
            if low[node] == index[node] {
                let start = open.iter().rposition(|held| *held == node).unwrap_or(0);
                let component = open.split_off(start);
                let circles = component.len() > 1 || edges[node].contains(&node);
                for member in component {
                    on[member] = false;
                    out[member] = circles;
                }
            }
        }
    }
    out
}

// rewritten is one function with its steps and, when it may be entered
// again before it returns, its share of the stack. Its own operations are
// copied as they are, but for a return, which leaves by the block that
// holds the body so that the share is given back.
fn rewritten(
    bytes: &[u8],
    body: &FunctionBody<'_>,
    kind: &FuncType,
    again: bool,
) -> Fallible<Function> {
    let mut locals: Vec<(u32, ValType)> = Vec::new();
    let mut slots = u32::try_from(kind.params().len())?;
    for local in body.get_locals_reader()? {
        let (count, ty) = local?;
        slots += count;
        locals.push((count, value_type(ty)?));
    }
    let mut operators = Vec::new();
    let mut reader = body.get_operators_reader()?;
    while !reader.eof() {
        operators.push(reader.read_with_offset()?);
    }
    let end = body.range().end;
    let length = slots;
    if operators.iter().any(|(operator, _)| is_bulk(operator)) {
        locals.push((1, ValType::I32));
        slots += 1;
    }
    let frame = i32::try_from(FRAME + SLOT * slots)?;
    let mut out = Function::new(locals);
    if again {
        for instruction in [
            Instruction::GlobalGet(STACK),
            Instruction::I32Const(frame),
            Instruction::I32Sub,
            Instruction::GlobalSet(STACK),
            Instruction::GlobalGet(STACK),
            Instruction::I32Const(0),
            Instruction::I32LtS,
            Instruction::If(wasm_encoder::BlockType::Empty),
            Instruction::Unreachable,
            Instruction::End,
        ] {
            out.instruction(&instruction);
        }
    }
    step(&mut out, None);
    if again {
        out.instruction(&Instruction::Block(match kind.results() {
            [] => wasm_encoder::BlockType::Empty,
            [one] => wasm_encoder::BlockType::Result(value_type(*one)?),
            _ => return Err("the engine's functions give one result at most".into()),
        }));
    }
    let mut depth = 0_u32;
    for (at, (operator, offset)) in operators.iter().enumerate() {
        if again && matches!(operator, Operator::Return) {
            out.instruction(&Instruction::Br(depth));
            continue;
        }
        if is_bulk(operator) {
            out.instruction(&Instruction::LocalSet(length));
            step(&mut out, Some(length));
            out.instruction(&Instruction::LocalGet(length));
        }
        let to = operators.get(at + 1).map_or(end, |(_, next)| *next);
        out.raw(slice(bytes, &(*offset..to))?.iter().copied());
        match operator {
            Operator::Block { blockty } | Operator::Loop { blockty } | Operator::If { blockty } => {
                if matches!(blockty, BlockType::FuncType(_)) {
                    return Err("the engine's blocks take no parameters".into());
                }
                depth += 1;
                if matches!(operator, Operator::Loop { .. }) {
                    step(&mut out, None);
                }
            }
            Operator::End => depth = depth.saturating_sub(1),
            Operator::GlobalSet {
                global_index: POINTER,
            } => lowest(&mut out),
            _ => {}
        }
    }
    if again {
        for instruction in [
            Instruction::GlobalGet(STACK),
            Instruction::I32Const(frame),
            Instruction::I32Add,
            Instruction::GlobalSet(STACK),
            Instruction::End,
        ] {
            out.instruction(&instruction);
        }
    }
    Ok(out)
}

// lowest keeps the engine's stack pointer where it is the lowest yet.
fn lowest(out: &mut Function) {
    for instruction in [
        Instruction::GlobalGet(POINTER),
        Instruction::GlobalGet(LOW),
        Instruction::I32LtU,
        Instruction::If(wasm_encoder::BlockType::Empty),
        Instruction::GlobalGet(POINTER),
        Instruction::GlobalSet(LOW),
        Instruction::End,
    ] {
        out.instruction(&instruction);
    }
}

fn is_bulk(operator: &Operator<'_>) -> bool {
    matches!(
        operator,
        Operator::MemoryCopy { .. } | Operator::MemoryFill { .. }
    )
}

// step takes one step, or for a bulk copy one for each 32 bytes of the
// length a local holds, and stops the engine when none is left.
fn step(out: &mut Function, length: Option<u32>) {
    out.instruction(&Instruction::GlobalGet(STEPS));
    match length {
        None => {
            out.instruction(&Instruction::I64Const(1));
        }
        Some(local) => {
            for instruction in [
                Instruction::LocalGet(local),
                Instruction::I64ExtendI32U,
                Instruction::I64Const(BULK_SHIFT),
                Instruction::I64ShrU,
            ] {
                out.instruction(&instruction);
            }
        }
    }
    for instruction in [
        Instruction::I64Sub,
        Instruction::GlobalSet(STEPS),
        Instruction::GlobalGet(STEPS),
        Instruction::I64Const(0),
        Instruction::I64LtS,
        Instruction::If(wasm_encoder::BlockType::Empty),
        Instruction::Unreachable,
        Instruction::End,
    ] {
        out.instruction(&instruction);
    }
}
