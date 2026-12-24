// Stands in for the helpdesk the desk imports from: it serves
// testdata/old-helpdesk.json where the stack's Dev environment looks.
//
//   bun scripts/old-helpdesk.ts
//   superschematic stack run Dev desk-api-import-helpdesk --stack schemas/services/desk-stack
const server = Bun.serve({
  hostname: '127.0.0.1',
  port: 4391,
  routes: { '/export.json': new Response(Bun.file(new URL('../testdata/old-helpdesk.json', import.meta.url))) }
});
console.log(`the old helpdesk's export is at ${server.url}export.json`);
