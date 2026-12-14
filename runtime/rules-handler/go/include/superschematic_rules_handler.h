/*
 * C ABI of development mode's handler (D117): runtime/engine/rust/
 * rules-handler-wasm, src/ffi.rs, the native build of the module
 * @superschematic/rules-handler loads. src/lib.rs states each operation's
 * documents.
 *
 * Each operation reads in_len bytes of JSON at in_ptr and writes a pointer
 * to its output document, and the document's length, through out_ptr and
 * out_len. It returns HANDLER_OK with the operation's output, HANDLER_ERROR
 * with {"error":{"code","message"}}, or HANDLER_BAD_ARGUMENTS when an out
 * pointer is null (nothing is written). Release every output with
 * handler_free. handler_alloc and handler_dealloc exist in the wasm32 build
 * alone.
 */
#ifndef SUPERSCHEMATIC_RULES_HANDLER_H
#define SUPERSCHEMATIC_RULES_HANDLER_H

#include <stddef.h>
#include <stdint.h>

#define HANDLER_OK 0
#define HANDLER_ERROR 1
#define HANDLER_BAD_ARGUMENTS 2

int32_t handler_run(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_route(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_respond(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_events(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_tool(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_bridge(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_core(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_layout(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
int32_t handler_declare(const uint8_t *in_ptr, size_t in_len, uint8_t **out_ptr, size_t *out_len);
void handler_free(uint8_t *ptr, size_t len);

#endif
