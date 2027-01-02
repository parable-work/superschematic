// Generate the registry's plain API option schemas using the schema-config
// workspace's ts-json-schema-generator. Read the type name and optionality
// from each decorator signature so changing an argument also changes Args.
// Handle arguments, callbacks and generic decorators need the loader's own
// interpretation and are deliberately outside this list.
import { writeFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { createGenerator, createProgram, ts } from "ts-json-schema-generator";

const selected = ["bodyLimit", "hmacVerified", "httpBinaryStream", "idempotent", "paginated", "rateLimit", "timeout"];
const config = {
  path: fileURLToPath(new URL("../../api/src/decorators.ts", import.meta.url)),
  tsconfig: fileURLToPath(new URL("../../api/tsconfig.json", import.meta.url)),
  expose: "none",
  topRef: false,
};
const program = createProgram(config);
const generator = createGenerator({ ...config, tsProgram: program });
const source = program.getSourceFile(config.path);
const options = {};
for (const name of selected) {
  const fn = source.statements.find(node => ts.isFunctionDeclaration(node) && node.name?.text === name);
  const param = fn?.parameters[0];
  if (!param || fn.parameters.length !== 1 || !ts.isTypeReferenceNode(param.type) || param.type.typeArguments) {
    throw new Error(`@${name} must take one named options type`);
  }
  const { $schema, definitions, ...schema } = generator.createSchema(param.type.typeName.getText(source));
  if (schema.type !== "object" || !schema.properties || schema.additionalProperties !== false || Object.keys(definitions).length) {
    throw new Error(`@${name} needs a plain object with no external references`);
  }

  // A unit step is how the TS declarations express whole numbers.
  for (const property of Object.values(schema.properties)) {
    if (property.type === "number" && property.multipleOf === 1) {
      property.type = "integer";
      delete property.multipleOf;
    }
  }
  // Extensions merge their own keys into RateLimitKeys. Check the key
  // against the extensions linked into the registry at application time.
  if (name === "rateLimit") delete schema.properties.key.enum;

  // OperationPage is also a definition in the schema-file JSON Schema.
  const args = name === "paginated"
    ? { $ref: "#/$defs/OperationPage", $defs: { OperationPage: schema } }
    : schema;
  options[name] = { optional: !!param.questionToken, args };
}

const out = process.argv[2] ?? new URL("../../../registry/api-decorator-args.json", import.meta.url);
writeFileSync(out, JSON.stringify(options, null, 2) + "\n");
