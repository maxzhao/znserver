(() => {
  'use strict';
  let settleReady, port, init, retry, deadline, hostless = window.parent === window;
  const ready = new Promise(resolve => { settleReady = resolve; });
  const pending = new Map();
  const focusListeners = new Set(), marksListeners = new Set();
  const subscribe = (set, cb) => { set.add(cb); return () => set.delete(cb); };
  const failure = code => ({code});
  function finishHandshake() {
    clearInterval(retry);
    clearTimeout(deadline);
  }
  function closePort(code) {
    if (port) port.close();
    port = undefined;
    for (const waiter of pending.values()) {
      clearTimeout(waiter.timer);
      waiter.reject(failure(code));
    }
    pending.clear();
  }
  function receivePort(event) {
    if (event.source !== window.parent || event.data?.zb !== 'port' || event.data.v !== 1 || event.ports.length !== 1) return;
    if (hostless) return;
    closePort('unavailable');
    init = undefined;
    const current = port = event.ports[0];
    current.onmessage = ({data: msg}) => {
      if (current !== port || !msg || typeof msg !== 'object') return;
      if (msg.t === 'init' && msg.v === 1) {
        init = msg;
        finishHandshake();
        settleReady(init);
      } else if (init && msg.t === 'focus') {
        for (const cb of focusListeners) cb(msg.id);
      } else if (init && msg.t === 'marks') {
        for (const cb of marksListeners) cb(msg);
      } else if (init && (msg.t === 'mark.result' || msg.t === 'prefs.result')) {
        const waiter = pending.get(msg.reqId);
        if (!waiter || waiter.reply !== msg.t) return;
        pending.delete(msg.reqId);
        clearTimeout(waiter.timer);
        if (!msg.ok) waiter.reject(failure(msg.code || 'unavailable'));
        else if (msg.t === 'mark.result') waiter.resolve({marksRev: msg.marksRev, marks: msg.marks});
        else waiter.resolve(msg.value);
      }
    };
  }
  async function request(t, reqId, fields) {
    const info = await ready;
    if (!info || hostless) throw failure('not_hosted');
    const kind = t.split('.')[0];
    if (!port || !init?.caps?.[kind]) throw failure('unavailable');
    if (typeof reqId !== 'string' || !reqId) throw failure('bad_request');
    if (pending.has(reqId)) throw failure('unavailable');
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => { pending.delete(reqId); reject(failure('timeout')); }, 5000);
      pending.set(reqId, {reply: `${kind}.result`, resolve, reject, timer});
      try { port.postMessage({t, reqId, ...fields}); }
      catch (_) { clearTimeout(timer); pending.delete(reqId); reject(failure('bad_request')); }
    });
  }
  function uuid() {
    // Opaque sandbox origins do not always expose secure-context randomUUID.
    const bytes = crypto.getRandomValues(new Uint8Array(16));
    bytes[6] = (bytes[6] & 15) | 64;
    bytes[8] = (bytes[8] & 63) | 128;
    const h = Array.from(bytes, b => b.toString(16).padStart(2, '0')).join('');
    return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
  }
  const markID = mark => mark?.id ?? mark?.markId;
  window.ZenBundle = {
    ready,
    focus: id => ready.then(info => { if (info && port) port.postMessage({t: 'focus', id}); }),
    onFocus: cb => subscribe(focusListeners, cb),
    mark: {
      add: (item, mark) => request('mark.add', markID(mark), {item, mark}),
      update: (item, mark) => request('mark.update', markID(mark), {item, mark}),
      delete: (item, markId) => request('mark.delete', markId, {item, mark: {id: markId}}),
    },
    onMarks: cb => subscribe(marksListeners, cb),
    prefs: {
      get: key => request('prefs.get', uuid(), {key}),
      set: (key, value) => request('prefs.set', uuid(), {key, value}),
      delete: key => request('prefs.delete', uuid(), {key}),
    },
  };
  if (hostless) { settleReady(null); return; }
  const hello = () => window.parent.postMessage({zb: 'hello', v: 1}, '*');
  let afterLoad;
  const removeLoadListeners = () => {
    window.removeEventListener('load', rehelloAfterLoad);
    window.removeEventListener('pageshow', rehelloAfterLoad);
  };
  function rehelloAfterLoad() {
    removeLoadListeners();
    // The parent iframe's load handler may revoke a port initialized early.
    // Send once in a later task, without relying on a peer close notification.
    afterLoad = setTimeout(() => {
      if (!hostless && window.parent !== window) hello();
    }, 0);
  }
  function stop() {
    hostless = true;
    window.removeEventListener('message', receivePort);
    removeLoadListeners();
    clearTimeout(afterLoad);
    finishHandshake();
    closePort('not_hosted');
    settleReady(null);
  }
  window.addEventListener('message', receivePort);
  window.addEventListener('load', rehelloAfterLoad);
  window.addEventListener('pageshow', rehelloAfterLoad);
  window.addEventListener('pagehide', stop, {once: true});
  hello();
  retry = setInterval(hello, 250);
  deadline = setTimeout(stop, 1500);
})();
