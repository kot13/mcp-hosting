(function (root) {
  "use strict";

  var BASE = "/_api/commerce/v1";
  var csrf = null;
  var lastCart = null;
  var listeners = Object.create(null);
  var pendingCheckout = null;

  function CommerceError(info) {
    this.name = "CommerceError";
    this.code = info.code || "internal";
    this.message = info.message || "Commerce request failed";
    this.status = info.status || 0;
    this.details = info.details || {};
    this.cart = info.cart || null;
    if (Error.captureStackTrace) Error.captureStackTrace(this, CommerceError);
  }
  CommerceError.prototype = Object.create(Error.prototype);
  CommerceError.prototype.constructor = CommerceError;

  function camelKey(key) {
    return key.replace(/_([a-z0-9])/g, function (_, ch) { return ch.toUpperCase(); });
  }

  function camelize(value) {
    if (Array.isArray(value)) return value.map(camelize);
    if (value && typeof value === "object") {
      var out = {};
      Object.keys(value).forEach(function (key) {
        out[camelKey(key)] = camelize(value[key]);
      });
      return out;
    }
    return value;
  }

  function clone(value) {
    return value == null ? value : JSON.parse(JSON.stringify(value));
  }

  function emit(name, payload, meta) {
    var list = listeners[name];
    if (!list) return;
    list.slice().forEach(function (fn) {
      try { fn(payload, meta); } catch (_) { /* observer errors do not undo server state */ }
    });
  }

  function on(name, fn) {
    if (typeof fn !== "function") throw new TypeError("listener must be a function");
    (listeners[name] || (listeners[name] = [])).push(fn);
    return function () { off(name, fn); };
  }

  function off(name, fn) {
    var list = listeners[name];
    if (!list) return;
    listeners[name] = list.filter(function (candidate) { return candidate !== fn; });
  }

  function randomKey() {
    if (root.crypto && typeof root.crypto.randomUUID === "function") {
      return root.crypto.randomUUID();
    }
    var bytes = new Uint8Array(16);
    if (root.crypto && typeof root.crypto.getRandomValues === "function") {
      root.crypto.getRandomValues(bytes);
    } else {
      for (var i = 0; i < bytes.length; i++) bytes[i] = Math.floor(Math.random() * 256);
    }
    return Array.prototype.map.call(bytes, function (b) { return ("0" + b.toString(16)).slice(-2); }).join("");
  }

  function encodeQuantity(quantity) {
    if (quantity === undefined) return 1;
    if (typeof quantity === "number") {
      if (!Number.isSafeInteger(quantity) || quantity <= 0) {
        throw new CommerceError({
          code: "validation_failed",
          message: "fractional quantities must be decimal strings; numbers must be positive safe integers"
        });
      }
      return quantity;
    }
    if (typeof quantity === "string" && quantity.length > 0) return quantity;
    throw new CommerceError({ code: "validation_failed", message: "quantity must be a positive integer or decimal string" });
  }

  function setCart(raw, notify) {
    if (!raw || typeof raw !== "object") return null;
    delete raw.csrf_token;
    var next = camelize(raw);
    var changed = JSON.stringify(next) !== JSON.stringify(lastCart);
    lastCart = next;
    if (notify && changed) emit("cart.changed", clone(next));
    return next;
  }

  async function request(method, path, body, idempotencyKey) {
    var headers = { "Accept": "application/json" };
    if (body !== undefined) headers["Content-Type"] = "application/json";
    if (csrf) headers["X-Commerce-CSRF"] = csrf;
    if (idempotencyKey) headers["Idempotency-Key"] = idempotencyKey;
    var response;
    try {
      response = await root.fetch(BASE + path, {
        method: method,
        headers: headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        credentials: "same-origin",
        cache: "no-store"
      });
    } catch (_) {
      throw new CommerceError({ code: "network_error", message: "Commerce response could not be received" });
    }
    var payload = null;
    try { payload = await response.json(); } catch (_) { /* handled below */ }
    if (payload && typeof payload.csrf_token === "string") csrf = payload.csrf_token;
    if (!response.ok) {
      var info = payload && payload.error ? payload.error : { code: "internal", message: "Commerce request failed" };
      var cart = null;
      if (info.details && info.details.cart) {
        cart = setCart(info.details.cart, true);
      }
      var error = new CommerceError({
        code: info.code, message: info.message, status: response.status,
        details: camelize(info.details || {}), cart: cart
      });
      error.raw = payload;
      throw error;
    }
    return payload || {};
  }

  async function ensureCSRF() {
    if (csrf) return;
    await cart.get();
  }

  var cart = {
    get: async function () {
      var payload = await request("GET", "/cart");
      return setCart(payload, true);
    },
    add: async function (input) {
      if (!input || typeof input.productId !== "string" || !input.productId) {
        throw new CommerceError({ code: "validation_failed", message: "productId is required" });
      }
      await ensureCSRF();
      var payload = await request("POST", "/cart/items", {
        product_id: input.productId, quantity: encodeQuantity(input.quantity)
      });
      return setCart(payload, true);
    },
    update: async function (itemId, input) {
      if (!itemId || !input) throw new CommerceError({ code: "validation_failed", message: "itemId and quantity are required" });
      await ensureCSRF();
      var payload = await request("PATCH", "/cart/items/" + encodeURIComponent(itemId), {
        quantity: encodeQuantity(input.quantity)
      });
      return setCart(payload, true);
    },
    remove: async function (itemId) {
      if (!itemId) throw new CommerceError({ code: "validation_failed", message: "itemId is required" });
      await ensureCSRF();
      var payload = await request("DELETE", "/cart/items/" + encodeURIComponent(itemId));
      return setCart(payload, true);
    },
    clear: async function () {
      await ensureCSRF();
      var payload = await request("DELETE", "/cart");
      return setCart(payload, true);
    }
  };

  async function checkout(customer) {
    if (!customer || typeof customer !== "object" || Array.isArray(customer)) {
      throw new CommerceError({ code: "validation_failed", message: "customer must be an object" });
    }
    var customerJSON = JSON.stringify(Object.fromEntries(
      Object.keys(customer).sort().map(function (key) { return [key, customer[key]]; })
    ));
    if (!pendingCheckout || pendingCheckout.customerJSON !== customerJSON) {
      if (!lastCart || !lastCart.quote) {
        var current = await cart.get();
        if (!current.quote) {
          throw new CommerceError({ code: current.items && current.items.length === 0 ? "cart_empty" : "confirmation_required",
            message: "The cart has no offer to confirm", status: 409, cart: current });
        }
        throw new CommerceError({ code: "confirmation_required", status: 409,
          message: "Show the refreshed cart and submit a new confirmation", cart: current });
      }
      pendingCheckout = { customerJSON: customerJSON, token: lastCart.quote.token, key: randomKey() };
    }
    var attempt = pendingCheckout;
    try {
      var payload = await request("POST", "/checkout", {
        customer: JSON.parse(attempt.customerJSON), quote_token: attempt.token
      }, attempt.key);
      if (!payload.order || typeof payload.order.id !== "string" || !payload.order.id) {
        throw new CommerceError({ code: "network_error", message: "Checkout returned an incomplete order response" });
      }
      if (pendingCheckout === attempt) pendingCheckout = null;
      var order = camelize(payload.order);
      if (payload.cart) {
        setCart(payload.cart, true);
      } else {
        lastCart = null;
      }
      emit("order.created", order, { replayed: !!payload.replayed });
      return order;
    } catch (error) {
      if (pendingCheckout === attempt && error instanceof CommerceError) {
        if (error.code === "confirmation_required") {
          pendingCheckout = null; // no order was stored; a confirmed retry is a new intent
          if (error.cart) lastCart = error.cart;
        } else if (error.status >= 400 && error.status < 500 && error.status !== 429) {
          pendingCheckout = null;
        }
      }
      throw error;
    }
  }

  var commerce = {
    cart: cart,
    checkout: checkout,
    on: on,
    off: off,
    CommerceError: CommerceError,
    get cartState() { return clone(lastCart); }
  };

  root.commerce = commerce;
})(typeof globalThis !== "undefined" ? globalThis : window);
