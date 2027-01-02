//! The host symbols shared by JIT linking and CLIF generation for both
//! JIT and AOT. Check the Rust function signatures before casting away
//! their types, then lower those same signatures for the target ISA.

use cranelift_codegen::ir::{types, AbiParam, FuncRef, Function, Type};
use cranelift_jit::JITBuilder;
use cranelift_module::{Linkage, Module};

use super::{DecodeContext, FilterContext};
use crate::DataplaneError;

trait AbiType {
    fn clif(pointer: Type) -> Type;
}

macro_rules! fixed_type {
    ($rust:ty, $clif:expr) => {
        impl AbiType for $rust {
            fn clif(_: Type) -> Type {
                $clif
            }
        }
    };
}

fixed_type!(i8, types::I8);
fixed_type!(i32, types::I32);
fixed_type!(i64, types::I64);
fixed_type!(u64, types::I64);
fixed_type!(f64, types::F64);

impl AbiType for usize {
    fn clif(pointer: Type) -> Type {
        pointer
    }
}

impl<T> AbiType for *const T {
    fn clif(pointer: Type) -> Type {
        pointer
    }
}

impl<T> AbiType for *mut T {
    fn clif(pointer: Type) -> Type {
        pointer
    }
}

macro_rules! runtime_helpers {
    ($($group:ident {
        $($field:ident: $symbol:ident($($arg:ty),*) $(-> $ret:ty)?;)*
    })*) => {
        $(
            $(const _: unsafe extern "C" fn($($arg),*) $(-> $ret)? = super::$symbol;)*

            pub(crate) struct $group {
                $(pub(crate) $field: FuncRef,)*
            }

            impl $group {
                pub(crate) fn declare(
                    module: &mut impl Module,
                    func: &mut Function,
                ) -> Result<Self, DataplaneError> {
                    let pointer = module.target_config().pointer_type();
                    Ok(Self {
                        $($field: {
                            let name = stringify!($symbol);
                            let mut sig = module.make_signature();
                            $(sig.params.push(AbiParam::new(<$arg>::clif(pointer)));)*
                            $(sig.returns.push(AbiParam::new(<$ret>::clif(pointer)));)?
                            let id = module.declare_function(name, Linkage::Import, &sig)
                                .map_err(|err| DataplaneError::Codegen(format!("import {name}: {err}")))?;
                            module.declare_func_in_func(id, func)
                        },)*
                    })
                }
            }
        )*

        /// Registers every `extern "C"` helper symbol on a Cranelift [`JITBuilder`].
        pub fn register_runtime_symbols(builder: &mut JITBuilder) {
            $($(builder.symbol(stringify!($symbol), super::$symbol as *const u8);)*)*
        }
    };
}

runtime_helpers! {
    RuntimeImports {
        open_object: ss_rt_open_object(*const u8, usize, *mut usize, *mut DecodeContext<'_>) -> i32;
        next_key: ss_rt_next_key(*const u8, usize, *mut usize, i8, *mut *const u8, *mut usize, *mut DecodeContext<'_>) -> i32;
        scan_i64: ss_rt_scan_i64_or_null(*const u8, usize, *mut usize, *mut i64, *mut DecodeContext<'_>, i32) -> i32;
        scan_f64: ss_rt_scan_f64_or_null(*const u8, usize, *mut usize, *mut f64, *mut DecodeContext<'_>, i32) -> i32;
        scan_bool: ss_rt_scan_bool_or_null(*const u8, usize, *mut usize, *mut i8, *mut DecodeContext<'_>, i32) -> i32;
        emit_i64: ss_rt_emit_i64(*mut DecodeContext<'_>, i32, i64) -> i32;
        emit_f64: ss_rt_emit_f64(*mut DecodeContext<'_>, i32, f64) -> i32;
        emit_bool: ss_rt_emit_bool(*mut DecodeContext<'_>, i32, i8) -> i32;
        record_i64_min: ss_rt_record_i64_min(*mut DecodeContext<'_>, i32, i64);
        record_i64_max: ss_rt_record_i64_max(*mut DecodeContext<'_>, i32, i64);
        record_f64_min: ss_rt_record_f64_min(*mut DecodeContext<'_>, i32, f64);
        record_f64_max: ss_rt_record_f64_max(*mut DecodeContext<'_>, i32, f64);
        handle_field: ss_rt_handle_field(*const u8, usize, *mut usize, *mut DecodeContext<'_>, i32) -> i32;
        handle_unknown: ss_rt_handle_unknown(*const u8, usize, *mut usize, *const u8, usize, *mut DecodeContext<'_>) -> i32;
        record_missing_word: ss_rt_record_missing_word(*mut DecodeContext<'_>, i32, u64);
        finish_row: ss_rt_finish_row(*const u8, usize, *mut usize, *const u64, i32, *mut DecodeContext<'_>) -> i32;
    }
    FilterImports {
        is_null: ss_rt_row_is_null(*const FilterContext<'_>, i32) -> i32;
        get_i64: ss_rt_row_get_i64(*const FilterContext<'_>, i32, *mut i64) -> i32;
        get_f64: ss_rt_row_get_f64(*const FilterContext<'_>, i32, *mut f64) -> i32;
        get_bool: ss_rt_row_get_bool(*const FilterContext<'_>, i32, *mut i8) -> i32;
        get_u128: ss_rt_row_get_u128(*const FilterContext<'_>, i32, *mut u64, *mut u64) -> i32;
        cmp_str: ss_rt_row_cmp_str(*const FilterContext<'_>, i32, i32, i32) -> i32;
        in_str: ss_rt_row_in_str(*const FilterContext<'_>, i32, i32, i32, i32, i32) -> i32;
        cmp_col_str: ss_rt_row_cmp_col_str(*const FilterContext<'_>, i32, i32, i32) -> i32;
    }
}
