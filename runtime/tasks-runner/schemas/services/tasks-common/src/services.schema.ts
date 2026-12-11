import { Generic } from "superscalar";
import { Nullable, Validate, strictJSON } from "@superschematic/schema";

@strictJSON
export abstract class EphemeralMountSpec {
  mountPath: Validate<
    string,
    {
      minLength: 2;
      maxLength: 512;
      pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
    }
  >;
  sizeLimitGib: Nullable<Validate<Generic.Int64, { min: 1; max: 1024 }>>;
}

@strictJSON
export abstract class ServiceResourcesSpec {
  vcpuMillis: Nullable<Validate<Generic.Int64, { min: 1; max: 256000 }>>;
  memoryMib: Nullable<Validate<Generic.Int64, { min: 1; max: 1048576 }>>;
  cpuRequestMillicores: Nullable<Validate<Generic.Int64, { min: 1; max: 256000 }>>;
  cpuLimitMillicores: Nullable<Validate<Generic.Int64, { min: 1; max: 256000 }>>;
  memoryRequestMib: Nullable<Validate<Generic.Int64, { min: 1; max: 1048576 }>>;
  memoryLimitMib: Nullable<Validate<Generic.Int64, { min: 1; max: 1048576 }>>;
  diskGib: Nullable<Validate<Generic.Int64, { min: 1; max: 4096 }>>;
}
