#ifndef SUPERSCHEMATIC_DATAPLANE_H
#define SUPERSCHEMATIC_DATAPLANE_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Opaque handle to a content-addressed Cranelift DataplaneEngine. */
typedef struct SsDpEngine SsDpEngine;

/* Opaque handle to a compiled schema machine-code kernel. */
typedef struct SsDpCompiledType SsDpCompiledType;

/* Allocates a new DataplaneEngine using the host native Cranelift ISA. */
SsDpEngine *ss_dp_engine_new(void);

/* Releases a DataplaneEngine handle. Safe to pass NULL. */
void ss_dp_engine_free(SsDpEngine *engine);

/*
 * Compiles a type from superschematic Schema IR JSON into native machine code.
 * Returns NULL on error and writes a newly allocated error string into *err_out
 * (free via ss_dp_string_free).
 */
SsDpCompiledType *ss_dp_compile_ir_json(
    const SsDpEngine *engine,
    const uint8_t *schema_ptr,
    size_t schema_len,
    const uint8_t *type_name_ptr,
    size_t type_name_len,
    char **err_out
);

/*
 * Compiles a sqlgen Arrow projection JSON document into native machine code.
 * Pass prefix_ptr = NULL / prefix_len = 0 for the default metadata prefix.
 * Returns NULL on error and writes an error message into *err_out.
 */
SsDpCompiledType *ss_dp_compile_arrow_json(
    const SsDpEngine *engine,
    const uint8_t *arrow_ptr,
    size_t arrow_len,
    const uint8_t *prefix_ptr,
    size_t prefix_len,
    char **err_out
);

/* Releases a compiled type handle. Safe to pass NULL. */
void ss_dp_type_free(SsDpCompiledType *ty);

/*
 * Invokes the Cranelift-compiled SWAR field-key dispatcher directly.
 * Returns the dense field index (>= 0) or -1 if unknown or invalid.
 */
int32_t ss_dp_type_dispatch_field(
    const SsDpCompiledType *ty,
    const uint8_t *key_ptr,
    size_t key_len
);

/* Returns the top-level field count compiled into ty, or -1 on NULL. */
int32_t ss_dp_type_field_count(const SsDpCompiledType *ty);

/* Returns the number of compiled nested object SWAR dispatchers, or -1 on NULL. */
int32_t ss_dp_type_nested_dispatch_count(const SsDpCompiledType *ty);

/*
 * Validates a single JSON object zero-DOM through the Cranelift kernel.
 *
 * Returns:
 *   0  -> valid (*errors_json_out is NULL)
 *   1  -> validation errors (*errors_json_out holds JSON error map)
 *  -1  -> JSON syntax or argument error (*err_out holds error message)
 *
 * Any non-NULL output string must be released via ss_dp_string_free.
 */
int32_t ss_dp_type_validate_json(
    const SsDpCompiledType *ty,
    const uint8_t *json_ptr,
    size_t json_len,
    int32_t refuse_unknown,
    char **errors_json_out,
    char **err_out
);

/*
 * Streams a newline-delimited JSON (JSONL) payload through the Cranelift kernel
 * in one FFI crossing.
 *
 * Returns:
 *   0  -> success (*summary_json_out holds JSON summary object)
 *  -1  -> JSON syntax or argument error (*err_out holds error message)
 *
 * Any non-NULL output string must be released via ss_dp_string_free.
 */
int32_t ss_dp_type_validate_jsonl_batch(
    const SsDpCompiledType *ty,
    const uint8_t *jsonl_ptr,
    size_t jsonl_len,
    int32_t refuse_unknown,
    char **summary_json_out,
    char **err_out
);

/* Releases a NUL-terminated string allocated by ss_dp_* functions. Safe on NULL. */
void ss_dp_string_free(char *ptr);

#ifdef __cplusplus
}
#endif

#endif /* SUPERSCHEMATIC_DATAPLANE_H */
