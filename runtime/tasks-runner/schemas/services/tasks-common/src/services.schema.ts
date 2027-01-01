import { Generic, Identity, Network } from "superscalar";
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

@strictJSON
export abstract class TaskServiceSpec {
  name: Validate<Identity.Slug, { maxLength: 128 }>;
  image: Validate<
    string,
    { minLength: 1; maxLength: 512; pattern: "^[a-z0-9][A-Za-z0-9._/:@-]{0,511}$" }
  >;
  command: Nullable<Validate<string[], { listMin: 1; listMax: 64; maxLength: 4096 }>>;
  env: Nullable<Generic.StringMap>;
  ports: Nullable<Validate<Network.Port[], { listMax: 64 }>>;
  tmpfsMount: Nullable<
    Validate<
      string,
      {
        minLength: 2;
        maxLength: 512;
        pattern: "^/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+))(?:/(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.(?:[^./\\x00\\r\\n][^/\\x00\\r\\n]*|\\.[^/\\x00\\r\\n]+)))*$";
      }
    >
  >;
  rootlessBuilder: Nullable<boolean>;
  privileged: Nullable<boolean>;
  runAsUser: Nullable<Validate<Generic.Int64, { min: 1; max: 2147483647 }>>;
  runAsGroup: Nullable<Validate<Generic.Int64, { min: 1; max: 2147483647 }>>;
  ephemeralMounts: Nullable<Validate<EphemeralMountSpec[], { listMax: 32 }>>;
  resources: Nullable<ServiceResourcesSpec>;
}
