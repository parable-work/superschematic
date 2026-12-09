import { prefixBucket, type Bucket } from './bucket.js';
import type { BucketConnection, StackEnv } from './stackconfig.js';

/*
Opens a bucket on the provider its connection names (#1088), the twin of
the Go runtime's bucket.Open and the Rust runtime's bucket::open: GCS's,
this package's ./gcs entry, which reaches the local target's emulator too;
S3's (./bucket-s3), Azure Blob Storage's (./bucket-azure) and a local
directory's (./bucket-local); under the connection's prefix. Each is
imported only when a connection names its provider, so a server on one
provider loads no other's code, and @google-cloud/storage, an optional peer
dependency, is needed only by a server whose buckets are on GCS. This is
the package's ./buckets entry; a Worker opens its buckets with ./r2.
*/

/** What openBucket takes beside the connection. */
export interface OpenBucketOptions {
  /** The environment a provider's client reads its credentials, and GCS's STORAGE_EMULATOR_HOST, from; process.env by default. */
  readonly env?: StackEnv;
}

/**
 * Opens the bucket a connection names, the value of a bucket field a stack
 * derives (loadBucket), on its provider and under its prefix. Opening makes
 * no request; the first operation does. Rejects for a connection no
 * provider opens, such as a Worker's R2 binding.
 */
export async function openBucket(connection: BucketConnection, options: OpenBucketOptions = {}): Promise<Bucket> {
  const bucket = await openProvider(connection, options);
  return connection.prefix ? prefixBucket(bucket, connection.prefix) : bucket;
}

async function openProvider(connection: BucketConnection, options: OpenBucketOptions): Promise<Bucket> {
  if (connection.binding !== undefined) {
    throw new Error(`bucket ${connection.name}: its connection names a Worker's R2 binding, which ./r2's openR2Bucket opens`);
  }
  switch (connection.provider) {
    case undefined: {
      const { openBucket: openGcsBucket } = await import('./gcs.js');
      return openGcsBucket(connection, options);
    }
    case 's3': {
      const { openS3Bucket } = await import('./bucket-s3.js');
      return openS3Bucket(connection, options);
    }
    case 'azure': {
      const { openAzureBucket } = await import('./bucket-azure.js');
      return openAzureBucket(connection, options);
    }
    case 'local': {
      if (!connection.root) throw new Error(`bucket ${connection.name}: open on local: the connection names no directory`);
      const { openLocalBucket } = await import('./bucket-local.js');
      return openLocalBucket(connection.name, connection.root);
    }
  }
  throw new Error(`bucket ${connection.name}: open on ${String(connection.provider)}: no such provider; want gcs, s3, azure or local`);
}
