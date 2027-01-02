import { describe, expect, test } from 'bun:test';
import { createHmac, randomUUID } from 'node:crypto';
import { existsSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { ObjectNotFoundError, contentBucket, contentObjectName, inMemoryBucket, prefixBucket, type Bucket, type ListPage } from './bucket';
import { openS3Bucket, presignV4, signV4 } from './bucket-s3';
import { presignV4 as presignR2 } from './r2';
import { openBucket } from './buckets';
import { loadBucket } from './stackconfig';

/*
The Bucket contract (D54, D142) on the providers beside GCS (#1088), each
opened by openBucket (./buckets) from the variables its bucket field reads,
as the Go runtime's bucket/providers_test.go and the Rust runtime's
tests/bucket_providers.rs run it: a local directory, always, bare and under
a prefix; and, when the environment names them, an S3-compatible store and
an Azure Blob Storage emulator, such as these containers:

  docker run --rm -d -p 7070:7070 -e ROOT_ACCESS_KEY=testkey \
    -e ROOT_SECRET_KEY=testsecret versity/versitygw posix /tmp
  docker run --rm -d -p 10000:10000 mcr.microsoft.com/azure-storage/azurite \
    azurite-blob --blobHost 0.0.0.0
  SUPERSCHEMATIC_TEST_S3_ENDPOINT=http://127.0.0.1:7070 \
  AWS_ACCESS_KEY_ID=testkey AWS_SECRET_ACCESS_KEY=testsecret \
  SUPERSCHEMATIC_TEST_AZURE_ENDPOINT=http://127.0.0.1:10000/devstoreaccount1 \
  AZURE_STORAGE_ACCOUNT_KEY=<Azurite's well-known key> \
  bun test src/bucket-providers.test.ts

The S3 run makes its bucket, SUPERSCHEMATIC_TEST_S3_BUCKET or test-bucket,
when it is missing, and puts its objects under a prefix of its own; the
Azure run makes a container of its own.
*/

/** Opens the bucket the variables of field B name. */
function open(pairs: Record<string, string>): Promise<Bucket> {
  const env = Object.fromEntries(Object.entries(pairs).map(([name, value]) => [`B_${name}`, value]));
  return openBucket(loadBucket('B', env));
}

const names = (page: ListPage): string[] => page.objects.map(object => object.name);
const text = async (bucket: Bucket, name: string): Promise<string> => new Response((await bucket.get(name)).body).text();

/** What every provider does alike. */
async function contract(bucket: Bucket): Promise<void> {
  const put = await bucket.put('products/a.png', 'png bytes', { contentType: 'image/png' });
  expect(put).toMatchObject({ name: 'products/a.png', size: 9, contentType: 'image/png', created: true });
  const head = await bucket.head('products/a.png');
  expect(head).toMatchObject({ name: 'products/a.png', size: 9, contentType: 'image/png' });
  expect(head?.updated).toBeInstanceOf(Date);
  expect(await bucket.head('products/none.png')).toBeUndefined();
  const read = await bucket.get('products/a.png');
  expect(read.object.contentType).toBe('image/png');
  expect(await new Response(read.body).text()).toBe('png bytes');
  const streamed = await bucket.put(
    'products/b.txt',
    new ReadableStream<Uint8Array>({
      start(controller) {
        controller.enqueue(new TextEncoder().encode('streamed '));
        controller.enqueue(new TextEncoder().encode('bytes'));
        controller.close();
      },
    }),
    { contentType: 'text/plain' }
  );
  expect(streamed.size).toBe(14);
  expect(await text(bucket, 'products/b.txt')).toBe('streamed bytes');

  // A put only when absent leaves the object there (D142).
  const again = await bucket.put('products/a.png', 'other', { contentType: 'image/png', ifAbsent: true });
  expect(again.created).toBe(false);
  expect(again.size).toBe(9);
  expect(await text(bucket, 'products/a.png')).toBe('png bytes');
  // Of puts of one name at once, one writes it.
  const racers = await Promise.all(Array.from({ length: 8 }, (_, i) => bucket.put('race/x', `racer ${i}`, { ifAbsent: true })));
  expect(racers.filter(racer => racer.created).length).toBe(1);
  expect(await text(bucket, 'race/x')).toStartWith('racer ');

  // A list reads names in order, a page at a time.
  await bucket.put('products/ab.png', 'ab');
  const first = await bucket.list({ prefix: 'products/', pageSize: 2 });
  expect(names(first)).toEqual(['products/a.png', 'products/ab.png']);
  const second = await bucket.list({ prefix: 'products/', pageSize: 2, pageToken: first.nextPageToken! });
  expect(names(second)).toEqual(['products/b.txt']);
  expect(second.nextPageToken).toBeUndefined();
  expect(second.objects[0]!.size).toBe(14);
  expect(names(await bucket.list({ prefix: 'products/a' }))).toEqual(['products/a.png', 'products/ab.png']);
  expect(names(await bucket.list())).toEqual(['products/a.png', 'products/ab.png', 'products/b.txt', 'race/x']);
  expect((await bucket.list({ prefix: 'none/' })).objects).toEqual([]);

  // A delete removes the object, and a second finds none.
  await bucket.delete('products/b.txt');
  await expect(bucket.delete('products/b.txt')).rejects.toBeInstanceOf(ObjectNotFoundError);
  await expect(bucket.get('products/b.txt')).rejects.toBeInstanceOf(ObjectNotFoundError);
  expect(await bucket.head('products/b.txt')).toBeUndefined();

  // A content bucket over it names each object by its bytes.
  const content = contentBucket(bucket);
  const one = await content.put('same bytes', { contentType: 'text/plain' });
  expect(one.created).toBe(true);
  const two = await content.put('same bytes');
  expect(two.created).toBe(false);
  expect(two.hash).toBe(one.hash);
  const missing = '0'.repeat(64);
  expect(await content.missing([one.hash, missing])).toEqual([missing]);
  await bucket.delete(contentObjectName(one.hash));

  for (const bad of ['a//b', '../a', 'a/']) await expect(bucket.put(bad, 'x')).rejects.toThrow();
  for (const name of ['products/a.png', 'products/ab.png', 'race/x']) await bucket.delete(name);
}

function tempRoot(): string {
  return join(tmpdir(), `bucket-providers-${randomUUID().replaceAll('-', '')}`);
}

describe('a bucket on a local directory', () => {
  test('keeps the contract, as files under its root', async () => {
    const root = tempRoot();
    try {
      const bucket = await open({ PROVIDER: 'local', ROOT: root });
      await contract(bucket);
      await bucket.put('a/b/c.txt', 'c');
      expect(readFileSync(join(root, 'a/b/c.txt'), 'utf8')).toBe('c');
      await bucket.delete('a/b/c.txt');
      expect(existsSync(join(root, 'a'))).toBe(false);
      await expect(bucket.head('.superschematic/x')).rejects.toThrow();
      await expect(bucket.signedUrl('a.png', { method: 'GET', expiresInSeconds: 60 })).rejects.toThrow('signs no URL');
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });

  test('keeps the contract under a prefix, which a file URL opens around', async () => {
    const root = tempRoot();
    try {
      const raw = await open({ PROVIDER: 'local', ROOT: root });
      await raw.put('outside.txt', 'o');
      const scoped = await open({ PROVIDER: 'local', ROOT: root, PREFIX: 'tenant-a' });
      await contract(scoped);
      await scoped.put('x.txt', 'x');
      expect(existsSync(join(root, 'tenant-a/x.txt'))).toBe(true);
      expect(names(await scoped.list())).toEqual(['x.txt']);
      const same = await open({ URL: `file://${root}` });
      expect(names(await same.list())).toEqual(['outside.txt', 'tenant-a/x.txt']);
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });
});

describe('openBucket', () => {
  test('refuses a Worker binding', async () => {
    await expect(openBucket({ name: 'media', binding: 'MEDIA' })).rejects.toThrow('openR2Bucket');
  });

  test('a prefix refuses names that leave it', async () => {
    const scoped = prefixBucket(inMemoryBucket('m'), 'a/');
    for (const bad of ['../x', 'x//y', 'x/', '/x', './x']) await expect(scoped.put(bad, 'x')).rejects.toThrow();
    expect((await scoped.put('x', 'x')).name).toBe('x');
    for (const bad of ['', 'a', '/a/', 'a//', '../']) expect(() => prefixBucket(inMemoryBucket('m'), bad)).toThrow();
  });
});

describe('S3 signing', () => {
  test("signs AWS's example of a presigned GET", () => {
    const url = presignV4(
      { method: 'GET', url: new URL('https://examplebucket.s3.amazonaws.com/test.txt'), query: [] },
      { accessKeyId: 'AKIAIOSFODNN7EXAMPLE', secretAccessKey: 'wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY' },
      'us-east-1',
      undefined,
      86400,
      new Date(Date.UTC(2013, 4, 24))
    );
    expect(url).toEndWith('X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404');
  });

  test('temporary credentials sign identical S3 and R2 URLs and bind request headers', async () => {
    const url = new URL('https://objects.example:9443/a%20b/%E2%98%83.txt');
    const keys = { accessKeyId: 'TEST', secretAccessKey: 'test-secret', sessionToken: 'a +b%/=' };
    const date = new Date('2026-01-02T03:04:05Z');
    const contentType = ' text/plain ';
    const signed = presignV4({ method: 'PUT', url, query: [] }, keys, 'auto', contentType, 600, date);
    expect(signed).toContain('X-Amz-Security-Token=a%20%2Bb%25%2F%3D');
    expect(signed).toEndWith('X-Amz-Signature=d8cda941bb030eac89cbc72415abc4717036272aa7849b927899af33deaf00b8');
    expect(await presignR2({
      ...keys, method: 'PUT', host: url.host, path: '/a b/\u2603.txt', date, region: 'auto', contentType, expiresInSeconds: 600,
    })).toBe(signed);

    const headers = signV4(
      { method: 'PUT', url, query: [['z', '/b'], ['a', 'a b']] },
      { 'Content-Type': contentType, 'If-None-Match': '*' }, keys, 'auto', 'UNSIGNED-PAYLOAD', date
    );
    expect(headers['x-amz-security-token']).toBe(keys.sessionToken);
    expect(headers.authorization).toEndWith('Signature=edca3a4c73f74c9f39b7e8b7b63f6585d3db1ee334be36e7a2fdc16331c96b00');
  });

  test("a PUT URL signs its content type, and a session token rides in it", async () => {
    const bucket = openS3Bucket(
      { name: 'media', provider: 's3', region: 'eu-west-1', pathStyle: false },
      { env: { AWS_ACCESS_KEY_ID: 'AKIDEXAMPLE', AWS_SECRET_ACCESS_KEY: 'secret', AWS_SESSION_TOKEN: 'tok' }, now: () => new Date(Date.UTC(2026, 0, 2, 3, 4, 5)) }
    );
    const url = new URL(await bucket.signedUrl('products/a b.png', { method: 'PUT', expiresInSeconds: 600, contentType: 'image/png' }));
    expect(url.host).toBe('media.s3.eu-west-1.amazonaws.com');
    expect(url.pathname).toBe('/products/a%20b.png');
    expect(url.searchParams.get('X-Amz-SignedHeaders')).toBe('content-type;host');
    expect(url.searchParams.get('X-Amz-Security-Token')).toBe('tok');
    expect(url.searchParams.get('X-Amz-Credential')).toBe('AKIDEXAMPLE/20260102/eu-west-1/s3/aws4_request');
    expect(url.href).not.toContain('secret');
    for (const bad of ['/a', 'a/', 'a//b', 'a/../b']) await expect(bucket.head(bad)).rejects.toThrow();
  });
});

const s3Endpoint = process.env.SUPERSCHEMATIC_TEST_S3_ENDPOINT ?? '';
const azureEndpoint = process.env.SUPERSCHEMATIC_TEST_AZURE_ENDPOINT ?? '';

describe('a bucket on an S3-compatible store', () => {
  test.skipIf(s3Endpoint === '')('keeps the contract, and signs URLs bound to a content type', async () => {
    const name = process.env.SUPERSCHEMATIC_TEST_S3_BUCKET || 'test-bucket';
    const probe = openS3Bucket({ name, endpoint: s3Endpoint, provider: 's3', region: 'us-east-1' });
    try {
      await probe.list({ pageSize: 1 });
    } catch {
      // Make the bucket: a PUT of its path, signed with the environment's keys.
      const url = new URL(`${s3Endpoint}/${name}`);
      const headers = signV4(
        { method: 'PUT', url, query: [] },
        {},
        { accessKeyId: process.env.AWS_ACCESS_KEY_ID!, secretAccessKey: process.env.AWS_SECRET_ACCESS_KEY! },
        'us-east-1',
        'e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855',
        new Date()
      );
      expect((await fetch(url, { method: 'PUT', headers })).ok).toBe(true);
    }
    const bucket = await open({
      PROVIDER: 's3',
      NAME: name,
      ENDPOINT: s3Endpoint,
      REGION: 'us-east-1',
      PATH_STYLE: 'true',
      PREFIX: `run-${randomUUID().slice(0, 12)}`,
    });
    await contract(bucket);
    await bucket.put('signed/a.txt', 'signed', { contentType: 'text/plain' });
    const got = await fetch(await bucket.signedUrl('signed/a.txt', { method: 'GET', expiresInSeconds: 60 }));
    expect(got.status).toBe(200);
    expect(await got.text()).toBe('signed');
    const put = await bucket.signedUrl('signed/b.png', { method: 'PUT', expiresInSeconds: 60, contentType: 'image/png' });
    const wrong = await fetch(put, { method: 'PUT', headers: { 'content-type': 'text/html' }, body: '<p>' });
    expect(wrong.ok).toBe(false);
    const right = await fetch(put, { method: 'PUT', headers: { 'content-type': 'image/png' }, body: 'png' });
    expect(right.ok).toBe(true);
    expect((await bucket.head('signed/b.png'))?.contentType).toBe('image/png');
    for (const object of ['signed/a.txt', 'signed/b.png']) await bucket.delete(object);
  });
});

/** Azurite's well-known account. */
const AZURITE_ACCOUNT = 'devstoreaccount1';

describe('a container on Azure Blob Storage', () => {
  test.skipIf(azureEndpoint === '')('keeps the contract, and signs URLs that bind no content type', async () => {
    const key = process.env.AZURE_STORAGE_ACCOUNT_KEY;
    expect(key).toBeTruthy();
    const container = `run${randomUUID().replaceAll('-', '')}`;
    // Make the container, with a request signed with the account's key.
    const date = new Date().toUTCString();
    const toSign = `PUT\n\n\n\n\n\n\n\n\n\n\n\nx-ms-date:${date}\nx-ms-version:2021-08-06\n/${AZURITE_ACCOUNT}/${AZURITE_ACCOUNT}/${container}\nrestype:container`;
    const signature = createHmac('sha256', Buffer.from(key!, 'base64')).update(toSign).digest('base64');
    const made = await fetch(`${azureEndpoint}/${container}?restype=container`, {
      method: 'PUT',
      headers: { 'x-ms-date': date, 'x-ms-version': '2021-08-06', authorization: `SharedKey ${AZURITE_ACCOUNT}:${signature}` },
    });
    expect(made.status).toBe(201);
    const bucket = await open({ PROVIDER: 'azure', NAME: container, ACCOUNT: AZURITE_ACCOUNT, ENDPOINT: azureEndpoint, PREFIX: 'media' });
    await contract(bucket);
    await bucket.put('signed/a.txt', 'signed', { contentType: 'text/plain' });
    const got = await fetch(await bucket.signedUrl('signed/a.txt', { method: 'GET', expiresInSeconds: 60 }));
    expect(got.status).toBe(200);
    expect(await got.text()).toBe('signed');
    await expect(bucket.signedUrl('signed/b.png', { method: 'PUT', expiresInSeconds: 60, contentType: 'image/png' })).rejects.toThrow('binds no Content-Type');
    const put = await bucket.signedUrl('signed/b.png', { method: 'PUT', expiresInSeconds: 60 });
    const wrote = await fetch(put, { method: 'PUT', headers: { 'x-ms-blob-type': 'BlockBlob', 'content-type': 'image/png' }, body: 'png' });
    expect(wrote.ok).toBe(true);
    expect((await bucket.head('signed/b.png'))?.size).toBe(3);
    for (const object of ['signed/a.txt', 'signed/b.png']) await bucket.delete(object);
  });
});
