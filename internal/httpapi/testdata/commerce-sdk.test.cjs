const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const vm = require("node:vm");
const { webcrypto } = require("node:crypto");

const source = readFileSync(join(__dirname, "..", "commerce-sdk-v1.js"), "utf8");
const customer = { name: "Test buyer" };
const cart = { csrf_token: "test-csrf", quote: { token: "quote-1", total_minor: 800 } };

function response(status, data) {
  return { status, ok: status < 400, json: async () => data };
}

function loadSDK(fetch) {
  const page = { fetch, crypto: webcrypto };
  vm.runInNewContext(source, page);
  return page.commerce;
}

test("checkout without a shown quote returns the cart for confirmation", async () => {
  const methods = [];
  const commerce = loadSDK(async (_, request) => {
    methods.push(request.method);
    return request.method === "GET" ? response(200, { ...cart }) : response(201, { order: { id: "order-1" } });
  });
  const quotesShown = [];
  commerce.on("cart.changed", next => quotesShown.push(next.quote.token));
  await assert.rejects(commerce.checkout(customer), error =>
    error.code === "confirmation_required" && error.cart.quote.token === "quote-1"
  );
  assert.deepEqual(methods, ["GET"]);
  assert.deepEqual(quotesShown, ["quote-1"]);
  assert.equal((await commerce.checkout(customer)).id, "order-1");
  assert.deepEqual(methods, ["GET", "POST"]);
});

test("retries an unreadable successful response with the same quote and key after refreshing the empty cart", async () => {
  const requests = [];
  let committed = false;
  const commerce = loadSDK(async (_, request) => {
    if (request.method === "GET") {
      return response(200, committed ? { csrf_token: "test-csrf", quote: null } : { ...cart });
    }
    requests.push(request);
    if (!committed) {
      committed = true;
      return { status: 201, ok: true, json: async () => { throw new Error("response body interrupted"); } };
    }
    return response(200, { order: { id: "order-1" }, replayed: true });
  });
  const events = [];
  commerce.on("order.created", (order, meta) => events.push([order.id, meta.replayed]));
  await commerce.cart.get();
  await assert.rejects(commerce.checkout(customer), { code: "network_error" });
  assert.deepEqual(events, []);
  await commerce.cart.get();
  assert.equal((await commerce.checkout(customer)).id, "order-1");
  assert.equal(requests[0].body, requests[1].body);
  assert.ok(requests[0].headers["Idempotency-Key"]);
  assert.equal(requests[0].headers["Idempotency-Key"], requests[1].headers["Idempotency-Key"]);
  assert.deepEqual(events, [["order-1", true]]);
});
