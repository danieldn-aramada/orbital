import { test, expect, APIRequestContext } from '@playwright/test';

// A cable is a link between two ports, set from either device's edit form, and
// both ends follow. A row whose only change is its link must still be saved:
// the modal closing is not evidence that anything was written.

const NS = 'e2e-cables';
const DC = `${NS}:datacenter-${NS}`;
const SRV = `${NS}:server-CAB1`;
const P1 = `${NS}:networkinterface-CAB1-NIC.1-1`;
const P2 = `${NS}:networkinterface-CAB1-NIC.1-2`;
const SW = `${NS}:networkdevice-SWCAB`;
const SWP = `${NS}:networkinterface-SWCAB-xe-0/0/1`;

async function gql(request: APIRequestContext, query: string, variables: any = {}) {
  const res = await request.post('/graphql', { data: { query, variables } });
  const body = await res.json();
  expect(body.errors, JSON.stringify(body.errors)).toBeUndefined();
  return body.data;
}

const peer = async (request: APIRequestContext, orbId: string) =>
  (await gql(request, `query($id: String!) { p: getNetworkInterface(orbId: $id) { connectedNetworkInterface { orbId } } }`,
    { id: orbId })).p?.connectedNetworkInterface?.orbId ?? null;

async function clean(request: APIRequestContext) {
  for (const [op, ids] of [
    ['deleteNetworkInterface', [P1, P2, SWP]], ['deleteNetworkDevice', [SW]], ['deleteServer', [SRV]], ['deleteDataCenter', [DC]],
  ] as const) {
    for (const orbId of ids) {
      await request.post('/graphql', { data: {
        query: `mutation C($orbId: String!) { ${op}(filter: { orbId: { eq: $orbId } }) { numUids } }`, variables: { orbId } } });
    }
  }
  await request.post('/graphql', { data: {
    query: `mutation C($name: String!) { deleteNamespace(filter: { name: { eq: $name } }) { numUids } }`, variables: { name: NS } } });
}

test.beforeEach(async ({ request }) => {
  await clean(request);
  await gql(request, `mutation S($ns: [AddNamespaceInput!]!, $dc: [AddDataCenterInput!]!) {
      addNamespace(input: $ns, upsert: true) { numUids }
      addDataCenter(input: $dc, upsert: true) { numUids } }`, {
    ns: [{ name: NS }],
    dc: [{ namespace: NS, orbId: DC, name: NS, version: 1,
      servers: [{ namespace: NS, orbId: SRV, name: 'cab1', serviceTag: 'CAB1', version: 1 }],
      networkDevices: [{ namespace: NS, orbId: SW, name: 'sw-cab', serialNumber: 'SWCAB', version: 1 }] }],
  });
  await gql(request, `mutation S($p: [AddNetworkInterfaceInput!]!) { addNetworkInterface(input: $p, upsert: true) { numUids } }`, {
    p: [
      { namespace: NS, orbId: SWP, name: 'xe-0/0/1', version: 1, networkDevice: { orbId: SW } },
      { namespace: NS, orbId: P2, name: 'NIC.1-2', version: 1, server: { orbId: SRV } },
    ],
  });
  await gql(request, `mutation S($p: [AddNetworkInterfaceInput!]!) { addNetworkInterface(input: $p, upsert: true) { numUids } }`, {
    p: [{ namespace: NS, orbId: P1, name: 'NIC.1-1', version: 1, server: { orbId: SRV }, connectedNetworkInterface: { orbId: SWP } }],
  });
});
test.afterEach(async ({ request }) => clean(request));

async function editRow(page: any, slug: string, owner: string, row: string) {
  await page.goto(`/${slug}?open=` + encodeURIComponent(owner));
  await page.locator('[data-generic-edit-id]').first().click();
  const modal = page.locator('.modal.is-active[id^="edit-modal-generic-"]');
  const picker = modal.locator(`[data-edit-member-row][data-row-orb-id="${row}"] [data-edit-row-rel="connectedNetworkInterface"]`);
  await expect(picker).toBeVisible();
  return { modal, picker };
}

test('a cable re-pointed from the switch edit form moves both ends', async ({ page, request }) => {
  const { modal, picker } = await editRow(page, 'network-devices', SW, SWP);
  await expect(picker.locator('option:checked')).toHaveText('cab1 · NIC.1-1');
  await picker.selectOption(P2);
  await modal.locator('[id^="generic-edit-submit-"]').click();
  await expect(modal).toBeHidden();

  await expect.poll(() => peer(request, SWP)).toBe(P2);
  expect(await peer(request, P2)).toBe(SWP);
  expect(await peer(request, P1), 'the port it was plugged into is cleared').toBeNull();
});

test('a cable unplugged from the server edit form clears the switch port', async ({ page, request }) => {
  const { modal, picker } = await editRow(page, 'servers', SRV, P1);
  await expect(picker.locator('option:checked')).toHaveText('sw-cab · xe-0/0/1');
  await picker.selectOption('');
  await modal.locator('[id^="generic-edit-submit-"]').click();
  await expect(modal).toBeHidden();

  await expect.poll(() => peer(request, P1)).toBeNull();
  expect(await peer(request, SWP)).toBeNull();
});
