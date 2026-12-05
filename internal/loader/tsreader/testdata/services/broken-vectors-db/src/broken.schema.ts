import { Embedding, Generic, Identity } from "superscalar";
import { Validate } from "@superschematic/schema";
import { AutoGenerate, Encrypted, index, key } from "@superschematic/db";

// Each declaration below is one the loader refuses (D84).

// A vector index with no metric, a parameter out of pgvector's range and
// another method's parameter; one over two keys that is unique; one over
// more dimensions than pgvector indexes.
@index<Doc>(["embedding"], { method: "hnsw", m: 1, lists: 10 })
@index<Doc>(["embedding", "title"], { name: "pair", method: "ivfflat", ops: "vector_l2_ops", unique: true })
@index<Doc>(["wide"], { name: "wide", method: "hnsw", ops: "vector_cosine_ops", efConstruction: 8 })
export abstract class Doc {
  @key
  id: AutoGenerate<Identity.UUID>;

  title: string;

  embedding: Validate<Embedding.Vector, { dimensions: 3 }>;

  wide: Validate<Embedding.Vector, { dimensions: 4096 }>;
}

// Encrypted<T> takes no @index (D85, #661): even typed Encrypted<T> fields
// (like Generic.Decimal) cannot be indexed directly; use @blindIndex instead.
@index<Sealed>(["rate"])
export abstract class Sealed {
  @key
  id: AutoGenerate<Identity.UUID>;

  rate: Encrypted<Validate<Generic.Decimal, { precision: 5, scale: 2 }>>;
}
