const assert = require('node:assert/strict');
const {webcrypto} = require('node:crypto');
const {once} = require('node:events');
const {readFileSync} = require('node:fs');
const path = require('node:path');
const {test} = require('node:test');
const {runInNewContext} = require('node:vm');
const {MessageChannel} = require('node:worker_threads');

const script = readFileSync(path.join(__dirname, 'bundle_bridge_v1.js'), 'utf8');

function page(t, hosted = true) {
  const window = new EventTarget();
  const hellos = [], timers = new Map(), ports = [];
  window.parent = hosted ? {postMessage: (msg, target) => hellos.push([structuredClone(msg), target])} : window;
  const fire = (type, fields) => window.dispatchEvent(Object.assign(new Event(type), fields));
  const schedule = (fn, delay) => {
    const id = Symbol();
    timers.set(id, {fn, delay});
    return id;
  };
  const clear = id => timers.delete(id);
  runInNewContext(script, {
    window, crypto: webcrypto, setTimeout: schedule, clearTimeout: clear,
    setInterval: schedule, clearInterval: clear,
  });
  t.after(() => { fire('pagehide'); for (const port of ports) port.close(); });
  return {
    api: window.ZenBundle, hellos, fire,
    runTimers(delay) {
      for (const [id, timer] of [...timers]) {
        if (timer.delay === delay && timers.delete(id)) timer.fn();
      }
    },
    connect(source = window.parent) {
      const {port1, port2} = new MessageChannel();
      ports.push(port1, port2);
      fire('message', {source, data: {zb: 'port', v: 1}, ports: [port2]});
      port1.postMessage({t: 'init', v: 1, focus: 'a', caps: {mark: true, prefs: true}});
      return port1;
    },
  };
}

const hello = [{zb: 'hello', v: 1}, '*'];
const timeout = {timeout: 2000};

test('standalone and unanswered handshakes resolve null without later hellos', timeout, async t => {
  const standalone = page(t, false);
  assert.equal(await standalone.api.ready, null);
  await assert.rejects(standalone.api.mark.add('a', {}), {code: 'not_hosted'});
  assert.deepEqual(standalone.hellos, []);
  const orphan = page(t);
  orphan.runTimers(1500);
  orphan.fire('load');
  orphan.fire('pageshow');
  orphan.runTimers(0);
  assert.deepEqual(orphan.hellos, [hello]);
  assert.equal(await orphan.api.ready, null);
  await assert.rejects(orphan.api.prefs.get('theme'), {code: 'not_hosted'});
});

test('v1 channel retains focus, marks, prefs, host errors, and request timeout', timeout, async t => {
  const p = page(t);
  assert.deepEqual(p.hellos, [hello]);
  const host = p.connect();
  assert.equal((await p.api.ready).focus, 'a');

  const focus = once(host, 'message');
  await p.api.focus('a');
  assert.deepEqual((await focus)[0], {t: 'focus', id: 'a'});
  const focused = new Promise(resolve => p.api.onFocus(resolve));
  host.postMessage({t: 'focus', id: 'b'});
  assert.equal(await focused, 'b');
  const marked = new Promise(resolve => p.api.onMarks(resolve));
  host.postMessage({t: 'marks', item: 'b', marksRev: 3, marks: []});
  assert.equal((await marked).marksRev, 3);

  const id = '00000000-0000-4000-a000-000000000001';
  for (const op of ['add', 'update', 'delete']) {
    const sent = once(host, 'message');
    const pending = p.api.mark[op]('b', op === 'delete' ? id : {id, note: 'note'});
    const [request] = await sent;
    assert.equal(request.t, `mark.${op}`);
    assert.equal(request.reqId, id);
    host.postMessage({t: 'mark.result', reqId: id, ok: true, marksRev: 3, marks: []});
    assert.equal((await pending).marksRev, 3);
  }
  for (const op of ['get', 'set', 'delete']) {
    const sent = once(host, 'message');
    const pending = p.api.prefs[op]('theme', 'dark');
    const [request] = await sent;
    assert.equal(request.t, `prefs.${op}`);
    assert.match(request.reqId, /^[0-9a-f-]{36}$/);
    host.postMessage({t: 'prefs.result', reqId: request.reqId, ok: true, value: 'dark'});
    assert.equal(await pending, 'dark');
  }
  const deniedMessage = once(host, 'message');
  const denied = assert.rejects(p.api.mark.add('b', {id}), {code: 'rate_limited'});
  await deniedMessage;
  host.postMessage({t: 'mark.result', reqId: id, ok: false, code: 'rate_limited'});
  await denied;
  const unansweredMessage = once(host, 'message');
  const unanswered = assert.rejects(p.api.prefs.get('theme'), {code: 'timeout'});
  await unansweredMessage;
  p.runTimers(5000);
  await unanswered;
});

test('early init is repaired once after iframe load, without a port-close notification', timeout, async t => {
  const p = page(t);
  const early = p.connect();
  const initial = await p.api.ready;
  assert.deepEqual(p.hellos, [hello]);
  p.fire('load');
  early.close(); // Simulate the parent iframe's load handler revoking early init.
  p.fire('pageshow');
  assert.deepEqual(p.hellos, [hello], 'do not post while the load handlers are still running');
  p.runTimers(0);
  assert.deepEqual(p.hellos, [hello, hello], 'post exactly one hello after both lifecycle events');
  const current = p.connect();
  const updated = new Promise(resolve => p.api.onFocus(resolve));
  current.postMessage({t: 'focus', id: 'b'});
  assert.equal(await updated, 'b'); // Wait until init on the replacement port was handled.
  assert.equal(await p.api.ready, initial, 'ready stays the original resolved promise');

  const sent = once(current, 'message');
  const prefs = p.api.prefs.get('theme');
  const [request] = await sent;
  assert.equal(request.t, 'prefs.get');
  current.postMessage({t: 'prefs.result', reqId: request.reqId, ok: true, value: 'dark'});
  assert.equal(await prefs, 'dark');
  p.fire('load');
  p.fire('pageshow');
  p.runTimers(0);
  assert.deepEqual(p.hellos, [hello, hello]);
});
