#ifndef SUPERSCHEMATIC_DATAPLANE_H
#define SUPERSCHEMATIC_DATAPLANE_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Standard Apache Arrow C Data Interface ABI structs (arrow/c/abi.h). */
#ifndef ARROW_C_DATA_INTERFACE
#define ARROW_C_DATA_INTERFACE

struct ArrowSchema {
    const char *format;
    const char *name;
    const char *metadata;
    int64_t flags;
    int64_t n_children;
    struct ArrowSchema **children;
    struct ArrowSchema *dictionary;
    void (*release)(struct ArrowSchema *);
    void *private_data;
};

struct ArrowArray {
    int64_t length;
    int64_t null_count;
    int64_t offset;
    int64_t n_buffers;
    int64_t n_children;
    const void **buffers;
    struct ArrowArray **children;
    struct ArrowArray *dictionary;
    void (*release)(struct ArrowArray *);
    void *private_data;
};

#endif /* ARROW_C_DATA_INTERFACE */

/* Opaque handle to a content-addressed Cranelift DataplaneEngine. */
typedef struct SsDpEngine SsDpEngine;

/* Opaque handle to a compiled schema machine-code kernel. */
typedef struct SsDpCompiledType SsDpCompiledType;

/* Opaque handle to a compiled filter predicate kernel. */
typedef struct SsDpCompiledFilter SsDpCompiledFilter;

/* Opaque handle to a compiled single-pass parent + child-table Arrow pipeline. */
typedef struct SsDpExplodedPipeline SsDpExplodedPipeline;

/* Opaque handle holding parent + child Arrow RecordBatches from one exploded decode. */
typedef struct SsDpExplodedBatchSet SsDpExplodedBatchSet;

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

/* Compiles a JSON-encoded FilterExpr bound to ty's schema. Returns NULL on error. */
SsDpCompiledFilter *ss_dp_compile_filter_json(
    const SsDpEngine *engine,
    const SsDpCompiledType *ty,
    const uint8_t *filter_ptr,
    size_t filter_len,
    char **err_out
);

/* Releases a compiled filter handle. Safe on NULL. */
void ss_dp_filter_free(SsDpCompiledFilter *filter);

/*
 * Streams JSONL directly through the Cranelift kernel into an Arrow RecordBatch
 * exported zero-copy via the Apache Arrow C Data Interface.
 *
 * Returns 0 on success (caller owns out_arrow_array and out_arrow_schema and must
 * call their release callbacks) or -1 on error (*err_out populated).
 * When validate != 0 and any rows fail validation, *errors_json_out receives a
 * JSON array of {row, errors} objects (free via ss_dp_string_free).
 */
int32_t ss_dp_type_decode_jsonl_to_arrow_c(
    const SsDpCompiledType *ty,
    const uint8_t *jsonl_ptr,
    size_t jsonl_len,
    int32_t refuse_unknown,
    int32_t validate,
    void *out_arrow_array,
    void *out_arrow_schema,
    char **errors_json_out,
    char **err_out
);

/*
 * Decodes JSONL into Arrow, evaluates filter via Cranelift machine code, compacts
 * matching rows, and exports the filtered batch zero-copy via Arrow C Data Interface.
 */
int32_t ss_dp_type_decode_and_filter_jsonl_to_arrow_c(
    const SsDpCompiledType *ty,
    const SsDpCompiledFilter *filter,
    const uint8_t *jsonl_ptr,
    size_t jsonl_len,
    void *out_arrow_array,
    void *out_arrow_schema,
    size_t *matched_rows_out,
    size_t *total_rows_out,
    char **err_out
);

/* Evaluates filter against JSONL rows and writes a JSON boolean mask into *mask_json_out. */
int32_t ss_dp_filter_eval_jsonl(
    const SsDpCompiledType *ty,
    const SsDpCompiledFilter *filter,
    const uint8_t *jsonl_ptr,
    size_t jsonl_len,
    char **mask_json_out,
    char **err_out
);

/* Compiles a single-pass exploded parent + child-table Arrow pipeline from IR JSON. */
SsDpExplodedPipeline *ss_dp_compile_exploded_pipeline_ir(
    const SsDpEngine *engine,
    const uint8_t *schema_ptr,
    size_t schema_len,
    const uint8_t *type_name_ptr,
    size_t type_name_len,
    const uint8_t *specs_ptr,
    size_t specs_len,
    char **err_out
);

/* Releases an exploded pipeline handle. Safe on NULL. */
void ss_dp_exploded_pipeline_free(SsDpExplodedPipeline *pipe);

/* Streams JSONL into an opaque SsDpExplodedBatchSet holding parent + child batches. */
SsDpExplodedBatchSet *ss_dp_exploded_decode_jsonl(
    const SsDpExplodedPipeline *pipe,
    const uint8_t *jsonl_ptr,
    size_t jsonl_len,
    int32_t refuse_unknown,
    int32_t validate,
    char **err_out
);

/* Writes JSON summary {parentRows, children, errors} of set into *info_json_out. */
int32_t ss_dp_batch_set_info_json(
    const SsDpExplodedBatchSet *set,
    char **info_json_out,
    char **err_out
);

/* Exports the parent RecordBatch from set zero-copy via Arrow C Data Interface. */
int32_t ss_dp_batch_set_export_parent_arrow_c(
    const SsDpExplodedBatchSet *set,
    void *out_arrow_array,
    void *out_arrow_schema,
    char **err_out
);

/* Exports a named child RecordBatch from set zero-copy via Arrow C Data Interface. */
int32_t ss_dp_batch_set_export_child_arrow_c(
    const SsDpExplodedBatchSet *set,
    const uint8_t *name_ptr,
    size_t name_len,
    void *out_arrow_array,
    void *out_arrow_schema,
    char **err_out
);

/* Releases an exploded batch set handle. Safe on NULL. */
void ss_dp_batch_set_free(SsDpExplodedBatchSet *set);

#ifdef __cplusplus
}
#endif

#endif /* SUPERSCHEMATIC_DATAPLANE_H */
