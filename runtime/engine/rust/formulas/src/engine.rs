//! The engine as this host drives it: one compiled module and the memory it
//! holds once it has started, both made once a process. A call runs on an
//! instance whose whole state is that one: a new one, or one an earlier
//! call left, put back.

use std::sync::{Mutex, OnceLock, PoisonError};

use wasmtime::{
    Caller, Config, Engine, Global, Instance, InstancePre, Linker, Memory, Module, Store, Trap, Val,
};

use crate::{Error, FailureClass, Options};

const WASM: &[u8] = include_bytes!("../engine/quickjs.wasm");
const PRELUDE: &str = include_str!("prelude.js");

// QuickJS's intrinsics (quickjs-wasi's Intrinsics) but for DATE,
// PERFORMANCE and WEAK_REF: a formula reads no clock and waits for no
// collection. EVAL stays, since the engine loads a source through it; the
// prelude takes the global away.
const INTRINSICS: i32 = INTRINSICS_ALL & !(DATE | PERFORMANCE | WEAK_REF);
const INTRINSICS_ALL: i32 = -1;
const DATE: i32 = 1;
const PERFORMANCE: i32 = 1 << 10;
const WEAK_REF: i32 = 1 << 9;

// The engine's own stack, which its interpreter checks and a source may
// catch the end of.
const OWN_STACK_BYTES: i32 = 256 * 1024;
// The host's stack a call may take, as the engine's tool reckons frames
// (its `stack` global), and what this runtime lets it take in fact. The
// reckoning is above what the compiled frames take, so the engine's count
// ends a call before the runtime does.
const RECKONED_STACK_BYTES: i32 = 1152 * 1024;
const RUNTIME_STACK_BYTES: usize = 2 * 1024 * 1024;
const THREAD_STACK_BYTES: usize = RUNTIME_STACK_BYTES + 512 * 1024;

const PAGE: usize = 64 * 1024;
// What a function that calls no other may write below the stack pointer
// without moving it: 128 bytes in LLVM, and here with room to spare.
const RED_ZONE: usize = 4096;

/// One call: a source, and its inputs as JSON, or none to check it alone.
pub(crate) struct Call<'a> {
    pub source: &'a str,
    pub inputs: Option<&'a str>,
}

/// What a call came to: a value's JSON, or what the source did.
pub(crate) enum Asked {
    Gave(String),
    Failed(FailureClass, String),
}

/// The engine once it has started.
struct Started {
    engine: Engine,
    linked: InstancePre<()>,
    /// The memory after the prelude, its stack pointer and the prelude's
    /// function.
    memory: Vec<u8>,
    stack_pointer: i32,
    call: i32,
    /// Instances earlier calls left, [`KEPT`] at most.
    kept: Mutex<Vec<Running>>,
}

// How many instances wait for the next calls. Each holds the engine's
// memory, a megabyte and a half.
const KEPT: usize = 4;

fn started() -> Result<&'static Started, Error> {
    static STARTED: OnceLock<Result<Started, String>> = OnceLock::new();
    STARTED
        .get_or_init(|| on_a_stack(Started::start).and_then(|started| started))
        .as_ref()
        .map_err(|message| Error::Host(message.clone()))
}

/// Compiles and starts the engine, unless the process has.
pub(crate) fn start() -> Result<(), Error> {
    started().map(drop)
}

/// Runs one call to its answer.
pub(crate) fn ask(call: &Call<'_>, options: &Options) -> Result<Asked, Error> {
    let started = started()?;
    on_a_stack(|| started.answer(call, options))
        .and_then(|asked| asked)
        .map_err(Error::Host)
}

// on_a_stack runs work on a thread of its own, whose stack holds the
// engine's deepest call whoever asks: a server's worker thread has less.
fn on_a_stack<T: Send>(work: impl FnOnce() -> T + Send) -> Result<T, String> {
    std::thread::scope(|scope| {
        std::thread::Builder::new()
            .name("formula".into())
            .stack_size(THREAD_STACK_BYTES)
            .spawn_scoped(scope, work)
            .map_err(|error| format!("no thread for the engine: {error}"))?
            .join()
            .map_err(|_| "the engine's thread panicked".to_owned())
    })
}

// What the engine asks its host: a clock that stands still, a random source
// that gives zeros, and output that goes nowhere. Anything else it imports
// is what no formula reaches, and stops the call.
fn linker(engine: &Engine, module: &Module) -> wasmtime::Result<Linker<()>> {
    const WASI: &str = "wasi_snapshot_preview1";
    let mut linker = Linker::new(engine);
    linker.func_wrap("env", "host_interrupt", || 0_i32)?;
    linker.func_wrap(
        WASI,
        "clock_time_get",
        |mut caller: Caller<'_, ()>, _clock: i32, _precision: i64, at: i32| {
            zeros(&mut caller, at, 8)
        },
    )?;
    linker.func_wrap(
        WASI,
        "random_get",
        |mut caller: Caller<'_, ()>, at: i32, length: i32| zeros(&mut caller, at, length),
    )?;
    linker.func_wrap(
        WASI,
        "fd_write",
        |mut caller: Caller<'_, ()>, _fd: i32, _iovs: i32, _count: i32, written: i32| {
            zeros(&mut caller, written, 4)
        },
    )?;
    linker.define_unknown_imports_as_traps(module)?;
    Ok(linker)
}

fn zeros(caller: &mut Caller<'_, ()>, at: i32, length: i32) -> wasmtime::Result<i32> {
    let memory = caller
        .get_export("memory")
        .and_then(wasmtime::Extern::into_memory)
        .ok_or_else(|| wasmtime::Error::msg("the engine has a memory"))?;
    let start = at as u32 as usize;
    let end = start + length as u32 as usize;
    memory
        .data_mut(caller)
        .get_mut(start..end)
        .ok_or_else(|| wasmtime::Error::msg("the engine asked past its memory"))?
        .fill(0);
    Ok(0)
}

impl Started {
    fn start() -> Result<Started, String> {
        let boot = || -> wasmtime::Result<Started> {
            let mut config = Config::new();
            config.max_wasm_stack(RUNTIME_STACK_BYTES);
            config.wasm_backtrace_max_frames(None);
            let engine = Engine::new(&config)?;
            let module = Module::new(&engine, WASM)?;
            let linked = linker(&engine, &module)?.instantiate_pre(&module)?;
            let mut running = Running::new(&engine, &linked)?;
            running.allow(i64::MAX)?;
            running.call("_initialize", &[])?;
            if running.call("qjs_init2", &[INTRINSICS])? != 0 {
                return Err(wasmtime::Error::msg("it did not start"));
            }
            running.call("qjs_set_max_stack_size", &[OWN_STACK_BYTES])?;
            let call = running.eval(PRELUDE, "prelude.js")?;
            if running.call("qjs_is_function", &[call])? == 0 {
                return Err(wasmtime::Error::msg("its prelude gave no function"));
            }
            let memory = running.memory.data(&running.store).to_vec();
            let stack_pointer = running
                .global("__stack_pointer")?
                .get(&mut running.store)
                .i32()
                .unwrap_or(0);
            Ok(Started {
                engine,
                linked,
                memory,
                stack_pointer,
                call,
                kept: Mutex::new(Vec::new()),
            })
        };
        boot().map_err(|error| format!("the engine did not start: {error:#}"))
    }

    fn answer(&self, call: &Call<'_>, options: &Options) -> Result<Asked, String> {
        let mut running = self
            .running(options)
            .map_err(|error| format!("no engine for the call: {error:#}"))?;
        let asked = match running.answer(self.call, call, options) {
            Ok(asked) => asked,
            Err(error) => running.stopped(&error, options)?,
        };
        // Memory that grew cannot be taken back, so the instance is dropped.
        if running.memory.data_size(&running.store) == self.memory.len() {
            let mut kept = self.kept.lock().unwrap_or_else(PoisonError::into_inner);
            if kept.len() < KEPT {
                kept.push(running);
            }
        }
        Ok(asked)
    }

    // running is an instance as it was once the engine had started.
    fn running(&self, options: &Options) -> wasmtime::Result<Running> {
        let kept = self
            .kept
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .pop();
        // The engine's stack is the memory's start, so what a call left
        // starts below the lowest address its stack reached.
        let (mut running, from) = match kept {
            Some(mut running) => {
                let low = running.global("low")?.get(&mut running.store).unwrap_i32();
                (running, (low as u32 as usize).saturating_sub(RED_ZONE))
            }
            None => (Running::new(&self.engine, &self.linked)?, 0),
        };
        let more = self.memory.len() - running.memory.data_size(&running.store);
        if more > 0 {
            let pages = u64::try_from(more / PAGE)?;
            running.memory.grow(&mut running.store, pages)?;
        }
        running.memory.data_mut(&mut running.store)[from..].copy_from_slice(&self.memory[from..]);
        for name in ["__stack_pointer", "low"] {
            running
                .global(name)?
                .set(&mut running.store, Val::I32(self.stack_pointer))?;
        }
        running.allow(i64::MAX)?;
        let limit = i32::try_from(options.memory_limit_bytes)?;
        running.call("qjs_set_memory_limit", &[limit])?;
        Ok(running)
    }
}

struct Running {
    store: Store<()>,
    instance: Instance,
    memory: Memory,
}

impl Running {
    fn new(engine: &Engine, linked: &InstancePre<()>) -> wasmtime::Result<Running> {
        let mut store = Store::new(engine, ());
        let instance = linked.instantiate(&mut store)?;
        let memory = instance
            .get_memory(&mut store, "memory")
            .ok_or_else(|| wasmtime::Error::msg("the engine has a memory"))?;
        Ok(Running {
            store,
            instance,
            memory,
        })
    }

    fn global(&mut self, name: &str) -> wasmtime::Result<Global> {
        self.instance
            .get_global(&mut self.store, name)
            .ok_or_else(|| wasmtime::Error::msg(format!("the engine has no global {name}")))
    }

    // allow gives the calls that follow their steps and the whole stack.
    fn allow(&mut self, steps: i64) -> wasmtime::Result<()> {
        self.global("steps")?
            .set(&mut self.store, Val::I64(steps))?;
        self.global("stack")?
            .set(&mut self.store, Val::I32(RECKONED_STACK_BYTES))
    }

    // call calls an export of whole numbers; one that gives nothing gives 0.
    fn call(&mut self, name: &str, given: &[i32]) -> wasmtime::Result<i32> {
        let function = self
            .instance
            .get_func(&mut self.store, name)
            .ok_or_else(|| wasmtime::Error::msg(format!("the engine has no function {name}")))?;
        let given: Vec<Val> = given.iter().map(|value| Val::I32(*value)).collect();
        let mut gave = [Val::I32(0)];
        let many = function.ty(&self.store).results().len();
        function.call(&mut self.store, &given, &mut gave[..many])?;
        Ok(gave[0].i32().unwrap_or(0))
    }

    // place writes a text and a zero after it to the engine's memory; None
    // when it has no room.
    fn place(&mut self, text: &str) -> wasmtime::Result<Option<i32>> {
        let Ok(length) = i32::try_from(text.len() + 1) else {
            return Ok(None);
        };
        let at = self.call("wasm_malloc", &[length])?;
        if at == 0 {
            return Ok(None);
        }
        let start = at as u32 as usize;
        self.memory.write(&mut self.store, start, text.as_bytes())?;
        self.memory
            .write(&mut self.store, start + text.len(), &[0])?;
        Ok(Some(at))
    }

    fn eval(&mut self, code: &str, file: &str) -> wasmtime::Result<i32> {
        let length = i32::try_from(code.len())?;
        match (self.place(code)?, self.place(file)?) {
            (Some(at), Some(name)) => self.call("qjs_eval", &[at, length, name, 0]),
            _ => Err(wasmtime::Error::msg("no room for the source")),
        }
    }

    // string makes a text a value of the engine's; None when it has no room.
    fn string(&mut self, text: &str) -> wasmtime::Result<Option<i32>> {
        let Some(at) = self.place(text)? else {
            return Ok(None);
        };
        let value = self.call("qjs_new_string", &[at, i32::try_from(text.len())?])?;
        self.call("wasm_free", &[at])?;
        Ok((self.call("qjs_is_exception", &[value])? == 0).then_some(value))
    }

    // text is the text of a value of the engine's that is a string; None
    // when the engine has no room for it.
    fn text(&mut self, value: i32) -> wasmtime::Result<Option<String>> {
        let at = self.call("qjs_get_string", &[value])?;
        if at == 0 {
            return Ok(None);
        }
        let data = &self.memory.data(&self.store)[at as u32 as usize..];
        let length = data.iter().position(|byte| *byte == 0).unwrap_or(0);
        Ok(Some(String::from_utf8_lossy(&data[..length]).into_owned()))
    }

    // answer evaluates a source to its function and calls the prelude's
    // function with it. An error is the engine's stop.
    fn answer(
        &mut self,
        prelude: i32,
        call: &Call<'_>,
        options: &Options,
    ) -> wasmtime::Result<Asked> {
        let steps = i64::try_from(options.steps).unwrap_or(i64::MAX);
        let full = || Asked::Failed(FailureClass::Memory, NO_MEMORY.to_owned());
        if call
            .inputs
            .is_some_and(|inputs| inputs.len() > options.memory_limit_bytes)
        {
            return Ok(full());
        }
        self.allow(steps)?;
        // The line break keeps a source's last comment from taking the
        // closing parenthesis with it.
        let loaded = self.eval(&format!("\"use strict\";({}\n)", call.source), "formula.js")?;
        let thrown = self.call("qjs_is_exception", &[loaded])? != 0;
        let (what, given) = match (thrown, call.inputs) {
            (true, _) => ("thrown", self.call("qjs_get_exception", &[])?),
            (false, Some(_)) => ("run", loaded),
            (false, None) => ("check", loaded),
        };
        self.allow(steps)?;
        let Some(what) = self.string(what)? else {
            return Ok(full());
        };
        let mut arguments = vec![what, given];
        if let (false, Some(inputs)) = (thrown, call.inputs) {
            let Some(inputs) = self.string(inputs)? else {
                return Ok(full());
            };
            arguments.push(inputs);
        }
        let list = self.call("wasm_malloc", &[16])?;
        if list == 0 {
            return Ok(full());
        }
        for (index, argument) in arguments.iter().enumerate() {
            self.memory.write(
                &mut self.store,
                list as u32 as usize + index * 4,
                &argument.to_le_bytes(),
            )?;
        }
        let this = self.call("qjs_get_undefined", &[])?;
        let count = i32::try_from(arguments.len())?;
        let answered = self.call("qjs_call", &[prelude, this, count, list])?;
        // The prelude catches what a source throws, so what leaves it is
        // the heap's end.
        if self.call("qjs_is_exception", &[answered])? != 0 {
            return Ok(full());
        }
        let Some(text) = self.text(answered)? else {
            return Ok(full());
        };
        let mut rest = text.chars();
        let kind = rest.next();
        let said = rest.as_str().to_owned();
        Ok(match kind {
            Some('v') => Asked::Gave(said),
            Some('r') => Asked::Failed(FailureClass::Result, said),
            Some('c') => Asked::Failed(FailureClass::Compile, said),
            Some('t') if thrown => Asked::Failed(FailureClass::Compile, said),
            Some('t') => Asked::Failed(FailureClass::Threw, said),
            _ => full(),
        })
    }

    // stopped is what a call the engine did not end came to: its steps or
    // its stack ran out, or it stopped for a reason of its own.
    fn stopped(&mut self, error: &wasmtime::Error, options: &Options) -> Result<Asked, String> {
        let Some(trap) = error.downcast_ref::<Trap>() else {
            return Err(format!("{error:#}"));
        };
        let left = |running: &mut Running, name: &str| -> i64 {
            running
                .global(name)
                .map_or(0, |global| match global.get(&mut running.store) {
                    Val::I32(value) => i64::from(value),
                    Val::I64(value) => value,
                    _ => 0,
                })
        };
        Ok(if left(self, "steps") < 0 {
            Asked::Failed(
                FailureClass::Timeout,
                format!(
                    "the function ran past its budget of {} steps",
                    options.steps
                ),
            )
        } else if left(self, "stack") < 0 || *trap == Trap::StackOverflow {
            Asked::Failed(FailureClass::Threw, TOO_DEEP.to_owned())
        } else {
            Asked::Failed(FailureClass::Threw, ENGINE_STOPPED.to_owned())
        })
    }
}

const NO_MEMORY: &str = "the function asked for more memory than its limit";
// What the engine itself says of a source that recurses past its own stack.
const TOO_DEEP: &str = "RangeError: Maximum call stack size exceeded";
const ENGINE_STOPPED: &str = "the engine stopped";
