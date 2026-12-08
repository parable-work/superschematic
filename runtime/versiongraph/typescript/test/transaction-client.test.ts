// transactionClient is the Client a generated facade's inTransaction runs
// on (#1033): each of the facade's transactions is a savepoint on what the
// caller's transaction runs its statements with, released when the
// operation returns, and rolled back to and released when it throws, so
// the caller's transaction, not the facade, commits the writes or rolls
// them back. The generated API's test runs a graph and a table write
// through it on Postgres (tsrestgen's TestGeneratedGraphTransactionEndToEnd).
import { expect, test } from "bun:test";
import { transactionClient } from "../dist/facade.js";

test("transactionClient runs a facade's transaction as a savepoint of the caller's", async () => {
  const ran: string[] = [];
  const tx = {
    async query(config: { text: string }) {
      ran.push(config.text);
      return { rows: [], rowCount: 0 };
    },
  };
  const client = transactionClient(tx);
  expect(
    await client.transact(async (conn) => {
      await conn.query("SELECT 1");
      return "kept";
    }),
  ).toBe("kept");
  await expect(
    client.transact(async (conn) => {
      await conn.query("SELECT 2");
      throw new Error("refused");
    }),
  ).rejects.toThrow("refused");
  expect(ran).toEqual([
    "SAVEPOINT superschematic_versiongraph",
    "SELECT 1",
    "RELEASE SAVEPOINT superschematic_versiongraph",
    "SAVEPOINT superschematic_versiongraph",
    "SELECT 2",
    "ROLLBACK TO SAVEPOINT superschematic_versiongraph",
    "RELEASE SAVEPOINT superschematic_versiongraph",
  ]);
});
