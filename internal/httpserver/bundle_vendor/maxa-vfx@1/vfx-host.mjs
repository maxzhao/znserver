import * as T from "three";
import {
  EffectComposer,
  RenderPass,
  EffectPass,
  BloomEffect,
  ShaderPass,
  ToneMappingEffect,
  ToneMappingMode,
} from "postprocessing";
import { BatchedRenderer, ParticleSystem, QuarksLoader } from "three.quarks";
import {
  createVfxTextureAtlas,
  makeDepthUniforms,
  createImpactPostPass,
  resetImpactPostUniforms,
  setImpactTargetWorldPos,
  collectCrossedCues,
  createSeededRng,
} from "maxa-vfx/kit";
import { mountVfxPresets, adaptVfxEvents, resolveVfxPresetSpec } from "maxa-vfx/presets";

export { adaptVfxEvents, resolveVfxPresetSpec };

const REDUCED = typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion:reduce)").matches;
const DEFAULT_BLOOM_INTENSITY = 0.75;

export function createVfxHost(ctx) {
  const { renderer, scene, camera, rootObject, config } = ctx;
  const vfCfg = config?.capabilities?.vfx || {};
  const texLoader = new T.TextureLoader();
  texLoader.setCrossOrigin("anonymous");
  const texCache = new Map();

  function loadTexture(relOrUrl, srgb = false) {
    const key = `${relOrUrl}:${srgb ? 1 : 0}`;
    if (texCache.has(key)) return texCache.get(key);
    const url = /^(https?:|data:|blob:|\.?\/)/.test(relOrUrl)
      ? relOrUrl
      : new URL(`./textures/${relOrUrl}`, import.meta.url).href;
    const tex = texLoader.load(url);
    tex.colorSpace = srgb ? T.SRGBColorSpace : T.NoColorSpace;
    texCache.set(key, tex);
    return tex;
  }

  const quarksLoader = new QuarksLoader();
  quarksLoader.setCrossOrigin("anonymous");

  const vfxRoot = new T.Group();
  vfxRoot.name = "__maxa_vfx_root__";
  scene.add(vfxRoot);

  const batchedRenderer = new BatchedRenderer();
  batchedRenderer.name = "__quarks_batched_renderer__";
  scene.add(batchedRenderer);

  const viewW = typeof innerWidth === "number" ? innerWidth : 1280;
  const viewH = typeof innerHeight === "number" ? innerHeight : 720;
  const isMobile = (typeof navigator !== "undefined" ? (navigator.maxTouchPoints || 0) : 0) > 1 && Math.min(viewW, viewH) < 820;
  const atlas = createVfxTextureAtlas(isMobile);
  const depthShared = makeDepthUniforms();
  const drawBuf = new T.Vector2(1, 1);

  let depthTarget = null;
  let composer = null;
  let bloomEffect = null;
  let toneEffect = null;
  let impactPass = null;
  let bloomEnabled = vfCfg.bloom !== false;
  let traumaLevel = 0;
  let hitstopLeft = 0;
  let dummy = null;
  let mountedEventsSpec = null;
  let mountedPresetSpec = null;
  const glErrors = [];
  const dummyBase = new WeakMap();
  const systems = new Set();
  const timers = { loopId: null, bursts: [] };
  const presetsHandles = [];
  const updateCallbacks = new Set();
  const disposeCallbacks = new Set();

  function initPost() {
    if (!renderer) return;
    renderer.getDrawingBufferSize(drawBuf);
    const w = Math.max(1, drawBuf.x);
    const h = Math.max(1, drawBuf.y);
    const gl2 = !!renderer.capabilities?.isWebGL2;

    if (gl2) {
      depthTarget = new T.WebGLRenderTarget(w, h, {
        minFilter: T.NearestFilter,
        magFilter: T.NearestFilter,
      });
      depthTarget.depthTexture = new T.DepthTexture(w, h, T.FloatType);
      depthTarget.depthTexture.format = T.DepthFormat;
      depthShared.tDepth.value = depthTarget.depthTexture;
      depthShared.uResolution.value.set(w, h);
      depthShared.uHasDepth.value = 1.0;
    }

    composer = new EffectComposer(renderer, {
      frameBufferType: T.HalfFloatType,
      multisampling: gl2 ? 4 : 0,
    });
    composer.addPass(new RenderPass(scene, camera));

    bloomEffect = new BloomEffect({
      mipmapBlur: true,
      luminanceThreshold: vfCfg.bloomThreshold ?? 1.08,
      luminanceSmoothing: 0.14,
      intensity: bloomEnabled ? (vfCfg.bloomIntensity ?? DEFAULT_BLOOM_INTENSITY) : 0,
      radius: 0.52,
    });
    toneEffect = new ToneMappingEffect({ mode: ToneMappingMode.NEUTRAL });
    composer.addPass(new EffectPass(camera, bloomEffect, toneEffect));

    impactPass = createImpactPostPass(viewW / Math.max(viewH, 1), ShaderPass, "tDiffuse");
    const impactMat = impactPass?.fullscreenMaterial;
    if (impactMat) {
      impactMat.vertexShader = "varying vec2 vUv;void main(){vUv=position.xy*0.5+0.5;gl_Position=vec4(position.xy,1.0,1.0);}";
      impactMat.depthTest = false;
      impactMat.depthWrite = false;
      impactMat.needsUpdate = true;
      impactPass.uniforms = impactMat.uniforms;
    }
    composer.addPass(impactPass);
  }
  initPost();

  function setSize(w, h) {
    if (!renderer) return;
    renderer.getDrawingBufferSize(drawBuf);
    const bw = Math.max(1, drawBuf.x);
    const bh = Math.max(1, drawBuf.y);
    if (depthTarget) {
      depthTarget.setSize(bw, bh);
      depthShared.tDepth.value = depthTarget.depthTexture;
      depthShared.uResolution.value.set(bw, bh);
    }
    if (composer) composer.setSize(w, h);
    if (impactPass) impactPass.uniforms.uAspect.value = w / Math.max(h, 1);
  }

  function setBloom(enabled) {
    bloomEnabled = !!enabled;
    if (bloomEffect) {
      bloomEffect.intensity = bloomEnabled ? (vfCfg.bloomIntensity ?? DEFAULT_BLOOM_INTENSITY) : 0;
    }
  }

  function setShadeMode(mode) {
    if (!toneEffect) return;
    toneEffect.mode = mode === "studio" ? ToneMappingMode.NEUTRAL : ToneMappingMode.LINEAR;
  }

  function shakeCamera(trauma = 0.5) {
    if (REDUCED) return;
    traumaLevel = Math.min(1, traumaLevel + Math.max(0, trauma));
  }

  function hitstop(ms = 65) {
    if (REDUCED) return;
    hitstopLeft = Math.max(hitstopLeft, Math.max(0, ms) / 1000);
  }

  function getTimeScale() {
    return hitstopLeft > 0 ? 0.04 : 1.0;
  }

  function triggerImpactPost(worldPos, opts = {}) {
    if (!impactPass) return;
    const u = impactPass.uniforms;
    if (worldPos && !setImpactTargetWorldPos(impactPass, worldPos, camera)) return;
    if (opts.shockwaveStrength != null) u.uShockwaveStrength.value = opts.shockwaveStrength;
    if (opts.shockwaveProgress != null) u.uShockwaveProgress.value = opts.shockwaveProgress;
    if (opts.chroma != null) u.uChroma.value = opts.chroma;
    if (opts.flash != null) u.uFlash.value = opts.flash;
    if (opts.heatHaze != null) u.uHeatHaze.value = opts.heatHaze;
    if (opts.impactFrame != null && !REDUCED) u.uImpactFrame.value = opts.impactFrame;
    if (opts.impactMode != null) u.uImpactMode.value = opts.impactMode;
    if (opts.washColorA) u.uWashColorA.value.set(opts.washColorA);
    if (opts.washColorB) u.uWashColorB.value.set(opts.washColorB);
    if (opts.colorWash != null) u.uColorWash.value = opts.colorWash;
  }

  function clearImpactPost() {
    if (impactPass) resetImpactPostUniforms(impactPass);
  }

  function createParticles(psConfig, parent = vfxRoot) {
    const sys = new ParticleSystem(psConfig);
    systems.add(sys);
    batchedRenderer.addSystem(sys);
    parent.add(sys.emitter);
    return sys;
  }

  function destroyParticles(sys) {
    if (!sys) return;
    systems.delete(sys);
    batchedRenderer.deleteSystem(sys);
    sys.emitter?.parent?.remove(sys.emitter);
  }

  function ensureDummy() {
    if (dummy) return dummy;
    const g = new T.Group();
    const m = new T.MeshStandardMaterial({ color: 0x5c6b7a, roughness: 0.72, metalness: 0.14 });
    for (const [gm, y] of [
      [new T.CapsuleGeometry(0.18, 0.66, 6, 12), 1.15],
      [new T.SphereGeometry(0.13, 12, 10), 1.67],
      [new T.CylinderGeometry(0.16, 0.12, 0.78, 12), 0.39],
    ]) {
      const ms = new T.Mesh(gm, m);
      ms.position.y = y;
      ms.castShadow = true;
      ms.receiveShadow = true;
      g.add(ms);
    }
    g.position.set(...(vfCfg.dummyOffset || [0, 0, 1.45]));
    g.visible = !!vfCfg.showDummy;
    scene.add(g);
    dummy = g;
    return g;
  }

  function setDummyVisible(v) {
    const d = ensureDummy();
    d.visible = !!v;
    if (!v) flashDummy(0);
  }

  function flashDummy(level, dirZ = 1, hexColor = null) {
    if (!dummy) return;
    if (!dummy.visible || level <= 0.001) {
      dummy.rotation.x = 0;
      dummy.traverse((n) => {
        if (n.isMesh && n.material && dummyBase.has(n.material)) {
          const orig = dummyBase.get(n.material);
          n.material.emissive.copy(orig.emissive);
          n.material.emissiveIntensity = orig.emissiveIntensity;
        }
      });
      return;
    }
    dummy.traverse((n) => {
      if (n.isMesh && n.material?.emissive) {
        if (!dummyBase.has(n.material)) {
          dummyBase.set(n.material, {
            emissive: n.material.emissive.clone(),
            emissiveIntensity: n.material.emissiveIntensity || 0,
          });
        }
        if (hexColor) {
          n.material.emissive.set(hexColor);
        } else {
          n.material.emissive.setHex(level > 0.5 ? 0x6ef6ff : 0x25ecf5);
        }
        n.material.emissiveIntensity = level * 0.85;
      }
    });
    dummy.rotation.x = level * 0.16 * dirZ;
  }

  function createBladeTracker({
    targetRoot = rootObject,
    tipNode = null,
    baseNode = null,
    socketName = "hand_r_weapon",
    tipOffset = [0, 0.78, 0.14],
    baseOffset = [0, 0.14, 0.02],
    maxPoints = 18,
    subdiv = 3,
    material,
  } = {}) {
    const totalCols = Math.max(4, (maxPoints - 1) * subdiv + 1);
    const positions = new Float32Array(totalCols * 2 * 3);
    const uvs = new Float32Array(totalCols * 2 * 2);
    const indices = [];
    for (let i = 0; i < totalCols; i++) {
      const u = i / (totalCols - 1);
      uvs[i * 4 + 0] = u;
      uvs[i * 4 + 1] = 0;
      uvs[i * 4 + 2] = u;
      uvs[i * 4 + 3] = 1;
      if (i < totalCols - 1) {
        const a = i * 2;
        indices.push(a, a + 2, a + 1, a + 1, a + 2, a + 3);
      }
    }
    const geo = new T.BufferGeometry();
    const posAttr = new T.BufferAttribute(positions, 3);
    posAttr.setUsage(T.DynamicDrawUsage);
    geo.setAttribute("position", posAttr);
    geo.setAttribute("uv", new T.BufferAttribute(uvs, 2));
    geo.setIndex(indices);

    const mesh = new T.Mesh(geo, material);
    mesh.frustumCulled = false;
    mesh.visible = false;
    vfxRoot.add(mesh);

    const bases = Array.from({ length: maxPoints }, () => new T.Vector3());
    const tips = Array.from({ length: maxPoints }, () => new T.Vector3());
    const tipOffV = new T.Vector3(...tipOffset);
    const baseOffV = new T.Vector3(...baseOffset);
    const curBase = new T.Vector3();
    const curTip = new T.Vector3();
    const qTmp = new T.Quaternion();
    const outB = new T.Vector3();
    const outT = new T.Vector3();
    let count = 0;
    let lastTime = -1;

    function readSockets(bOut, tOut) {
      targetRoot?.updateMatrixWorld(true);
      const bN = baseNode && targetRoot?.getObjectByName(baseNode);
      const tN = tipNode && targetRoot?.getObjectByName(tipNode);
      if (bN && tN) {
        bN.getWorldPosition(bOut);
        tN.getWorldPosition(tOut);
        return true;
      }
      const sock = targetRoot?.getObjectByName(socketName);
      if (!sock) return false;
      sock.getWorldPosition(bOut);
      sock.getWorldQuaternion(qTmp);
      tOut.copy(bOut).add(tipOffV.clone().applyQuaternion(qTmp));
      bOut.add(baseOffV.clone().applyQuaternion(qTmp));
      return true;
    }

    function catmull(arr, idx, frac, maxIdx, out) {
      const i0 = Math.max(0, idx - 1);
      const i1 = idx;
      const i2 = Math.min(maxIdx, idx + 1);
      const i3 = Math.min(maxIdx, idx + 2);
      const p0 = arr[i0];
      const p1 = arr[i1];
      const p2 = arr[i2];
      const p3 = arr[i3];
      const t = frac;
      const t2 = t * t;
      const t3 = t2 * t;
      out.set(
        0.5 * (2 * p1.x + (-p0.x + p2.x) * t + (2 * p0.x - 5 * p1.x + 4 * p2.x - p3.x) * t2 + (-p0.x + 3 * p1.x - 3 * p2.x + p3.x) * t3),
        0.5 * (2 * p1.y + (-p0.y + p2.y) * t + (2 * p0.y - 5 * p1.y + 4 * p2.y - p3.y) * t2 + (-p0.y + 3 * p1.y - 3 * p2.y + p3.y) * t3),
        0.5 * (2 * p1.z + (-p0.z + p2.z) * t + (2 * p0.z - 5 * p1.z + 4 * p2.z - p3.z) * t2 + (-p0.z + 3 * p1.z - 3 * p2.z + p3.z) * t3)
      );
    }

    function flushMesh() {
      if (count < 2) {
        mesh.visible = false;
        return;
      }
      mesh.visible = true;
      const maxIdx = count - 1;
      for (let i = 0; i < totalCols; i++) {
        const u = i / (totalCols - 1);
        const f = u * maxIdx;
        const idx = Math.min(maxIdx, Math.floor(f));
        const frac = f - idx;
        catmull(bases, idx, frac, maxIdx, outB);
        catmull(tips, idx, frac, maxIdx, outT);
        const v0 = i * 6;
        positions[v0 + 0] = outB.x;
        positions[v0 + 1] = outB.y;
        positions[v0 + 2] = outB.z;
        positions[v0 + 3] = outT.x;
        positions[v0 + 4] = outT.y;
        positions[v0 + 5] = outT.z;
      }
      posAttr.needsUpdate = true;
    }

    function pushPair(b, t) {
      for (let i = maxPoints - 1; i > 0; i--) {
        bases[i].copy(bases[i - 1]);
        tips[i].copy(tips[i - 1]);
      }
      bases[0].copy(b);
      tips[0].copy(t);
      count = Math.min(maxPoints, count + 1);
    }

    function reset() {
      count = 0;
      lastTime = -1;
      mesh.visible = false;
    }

    function sample(clipTime, action, mixer, activeWindowSec = 0.22) {
      if (clipTime < 0 || !readSockets(curBase, curTip)) return reset();
      const jumped = lastTime < 0 || clipTime < lastTime || clipTime - lastTime > 0.08;
      if (jumped && action && mixer) {
        const rbName = ctx.config?.capabilities?.animation?.rootBone || "root";
        const rb = targetRoot?.getObjectByName(rbName);
        const rx = rb?.position.x ?? 0;
        const rz = rb?.position.z ?? 0;
        count = 0;
        const savedT = action.time;
        const savedPaused = action.paused;
        action.paused = false;
        const steps = Math.min(maxPoints, 10);
        for (let i = steps - 1; i >= 0; i--) {
          const st = Math.max(0, clipTime - (i / Math.max(steps - 1, 1)) * activeWindowSec);
          action.time = st;
          mixer.update(0);
          if (readSockets(curBase, curTip)) pushPair(curBase, curTip);
        }
        action.time = savedT;
        action.paused = savedPaused;
        mixer.update(0);
        if (rb && ctx.state?.lockRootMotion) {
          rb.position.x = rx;
          rb.position.z = rz;
        }
        targetRoot?.updateMatrixWorld(true);
      } else {
        if (count === 0 || curTip.distanceToSquared(tips[0]) > 1e-5 || curBase.distanceToSquared(bases[0]) > 1e-5) {
          pushPair(curBase, curTip);
        }
      }
      lastTime = clipTime;
      flushMesh();
    }

    return {
      mesh,
      reset,
      sample,
      dispose() {
        vfxRoot.remove(mesh);
        geo.dispose();
      },
    };
  }

  function clearVfxTimers() {
    if (timers.loopId) {
      clearInterval(timers.loopId);
      timers.loopId = null;
    }
    timers.bursts.forEach(clearTimeout);
    timers.bursts = [];
  }

  function buildVfxUI(addG, ui, ops) {
    const { B, G, L, R, E, P, S, eTr } = ui;
    const trs = vfCfg.triggers || [{ id: "default", label: "触发" }];
    const ts = trs.length > 1 ? L("特效", trs.map((t) => [t.id, t.label || t.id]), () => {}) : null;
    const cur = () => (ts ? ts.value : trs[0].id);
    let vCd = vfCfg.cooldownMs ?? 800;
    const em = (m, i) => eTr(cur(), i == null ? { mode: m } : { mode: m, index: i });
    const clb = E("span", { c: "mut", t: `${vCd}ms` });
    const lb = G("循环", false, (v) => {
      clearVfxTimers();
      if (v) {
        em("loop");
        timers.loopId = setInterval(() => em("loop"), vCd);
      }
    });
    if (vfCfg.showDummy) ensureDummy();
    addG(
      ts,
      B(trs.length === 1 ? trs[0].label || "触发" : "触发", () => em("once")),
      B("连发", () => {
        clearVfxTimers();
        for (let i = 0; i < 4; i++) timers.bursts.push(setTimeout(() => em("burst", i), i * vCd));
      }),
      lb,
      B("重置", () => {
        P(lb, false);
        clearVfxTimers();
        clearImpactPost();
        eTr("__reset__", { mode: "reset" });
      }),
      R("间隔", 150, 2500, 50, vCd, (v) => {
        vCd = v;
        clb.textContent = `${v}ms`;
      }),
      clb,
      G("1.8m假人", !!vfCfg.showDummy, (v) => setDummyVisible(v)),
      G("Bloom", bloomEnabled, (v) => setBloom(v)),
      G("黑底", S.voidBg, (v) => ops.setVoid(v))
    );
  }

  async function mountConfiguredPresets() {
    let eventsSpec = vfCfg.events || null;
    if (!eventsSpec && vfCfg.eventsUrl) {
      eventsSpec = await fetch(vfCfg.eventsUrl, { cache: "no-store" })
        .then((r) => (r.ok ? r.json() : null))
        .catch(() => null);
    }
    let presetSpec = vfCfg.presetSpec || null;
    if (!presetSpec && vfCfg.presetSpecUrl) {
      presetSpec = await fetch(vfCfg.presetSpecUrl, { cache: "no-store" })
        .then((r) => (r.ok ? r.json() : null))
        .catch(() => null);
    }
    if (!presetSpec && (vfCfg.presets?.schema === "maxa.vfx-preset-spec/v1" || vfCfg.presets?.schema === "vfx-preset-spec/v1")) {
      presetSpec = vfCfg.presets;
    }
    if (eventsSpec || presetSpec || vfCfg.presets) {
      const evInput = eventsSpec || (vfCfg.presets !== presetSpec ? vfCfg.presets : null) || {};
      mountedEventsSpec = adaptVfxEvents(evInput);
      mountedPresetSpec = resolveVfxPresetSpec(presetSpec, mountedEventsSpec);
      const h = await mountVfxPresets(ctx, host, evInput, presetSpec);
      if (h) {
        if (h.adaptedEvents) mountedEventsSpec = h.adaptedEvents;
        if (h.presetSpec) mountedPresetSpec = h.presetSpec;
        presetsHandles.push(h);
      }
    }
  }

  const bgTextures = {};
  function getBgTex(theme) {
    if (bgTextures[theme]) return bgTextures[theme];
    const c = document.createElement("canvas");
    c.width = c.height = 128;
    const g2 = c.getContext("2d");
    const gr = g2.createRadialGradient(64, 64, 4, 64, 64, 90);
    if (theme === "light") {
      gr.addColorStop(0, "#f4f7fa");
      gr.addColorStop(1, "#cbd6e1");
    } else if (theme === "night") {
      gr.addColorStop(0, "#142230");
      gr.addColorStop(1, "#060b11");
    } else {
      gr.addColorStop(0, "#2d4c66");
      gr.addColorStop(1, "#142738");
    }
    g2.fillStyle = gr;
    g2.fillRect(0, 0, 128, 128);
    const tex = new T.CanvasTexture(c);
    tex.colorSpace = T.SRGBColorSpace;
    bgTextures[theme] = tex;
    return tex;
  }

  function setBg(theme = "dark", voidBg = false, night = false) {
    if (!composer) return;
    const key = theme === "light" ? "light" : night ? "night" : "dark";
    scene.background = voidBg ? new T.Color(0x020306) : getBgTex(key);
  }
  setBg(ctx.state?.theme || "dark", !!ctx.state?.voidBg, ctx.state?.lightPreset === "night");

  const savedCamPos = new T.Vector3();
  const savedCamQuat = new T.Quaternion();
  const shakeRng = createSeededRng(0x54a9e1);

  function renderFrame(dt, elapsed, stepSceneFn) {
    const dtScaled = dt * getTimeScale();
    if (hitstopLeft > 0) hitstopLeft = Math.max(0, hitstopLeft - dt);
    if (stepSceneFn) stepSceneFn(dtScaled, elapsed);

    for (const h of presetsHandles) h.update?.(dtScaled, elapsed);
    for (const cb of updateCallbacks) cb(dtScaled, elapsed);

    const st = ctx.state || {};
    const clipObj = st.clip && ctx.animations?.find((a) => a.name === st.clip);
    const holdParticles = !!(clipObj && !st.playing && st.clipTime > 0 && st.clipTime < clipObj.duration - 0.005);
    batchedRenderer.update(holdParticles ? 0 : dtScaled);

    if (impactPass) impactPass.uniforms.uTime.value = elapsed;

    if (!renderer || !composer) return;

    // 1. Opaque Depth Pre-Pass for soft particles & depth-faded shader intersections
    if (depthTarget && renderer.capabilities.isWebGL2) {
      renderer.getDrawingBufferSize(drawBuf);
      if (depthTarget.width !== drawBuf.x || depthTarget.height !== drawBuf.y) {
        depthTarget.setSize(Math.max(1, drawBuf.x), Math.max(1, drawBuf.y));
      }
      vfxRoot.visible = false;
      batchedRenderer.visible = false;
      const prevRt = renderer.getRenderTarget();
      renderer.setRenderTarget(depthTarget);
      renderer.clear(true, true, false);
      renderer.render(scene, camera);
      renderer.setRenderTarget(prevRt);
      vfxRoot.visible = true;
      batchedRenderer.visible = true;
      depthShared.tDepth.value = depthTarget.depthTexture;
      depthShared.uResolution.value.copy(drawBuf);
      depthShared.uCameraNear.value = camera.near;
      depthShared.uCameraFar.value = camera.far;
      depthShared.uHasDepth.value = 1.0;
      batchedRenderer.setDepthTexture(depthTarget.depthTexture);
    }

    // 2. Transient Camera Trauma Shake
    let shook = false;
    if (traumaLevel > 0.001 && !REDUCED) {
      const shake = traumaLevel * traumaLevel;
      savedCamPos.copy(camera.position);
      savedCamQuat.copy(camera.quaternion);
      camera.position.x += (shakeRng() - 0.5) * 0.14 * shake;
      camera.position.y += (shakeRng() - 0.5) * 0.12 * shake;
      camera.rotation.z += (shakeRng() - 0.5) * 0.025 * shake;
      traumaLevel = Math.max(0, traumaLevel - dt * 2.5);
      shook = true;
    }

    const prevTone = renderer.toneMapping;
    renderer.toneMapping = T.NoToneMapping;
    composer.render(dt);
    renderer.toneMapping = prevTone;

    if (shook) {
      camera.position.copy(savedCamPos);
      camera.quaternion.copy(savedCamQuat);
    }
  }

  function getQaDiagnostics() {
    const gl = renderer?.getContext?.();
    let glVendor = null;
    let glRenderer = null;
    let unmaskedRenderer = null;
    if (gl) {
      glVendor = gl.getParameter(gl.VENDOR);
      glRenderer = gl.getParameter(gl.RENDERER);
      const dbg = gl.getExtension("WEBGL_debug_renderer_info");
      if (dbg) unmaskedRenderer = gl.getParameter(dbg.UNMASKED_RENDERER_WEBGL);
      const err = gl.getError();
      if (err && err !== gl.NO_ERROR) glErrors.push(err);
    }
    return {
      bloomEnabled,
      clip: ctx.state?.clip || "",
      clipTime: ctx.state?.clipTime || 0,
      playing: Boolean(ctx.state?.playing),
      voidBg: Boolean(ctx.state?.voidBg),
      glVendor,
      glRenderer,
      unmaskedRenderer,
      glErrors: [...glErrors],
      rendererInfo: renderer?.info ? {
        calls: renderer.info.render.calls,
        triangles: renderer.info.render.triangles,
        geometries: renderer.info.memory.geometries,
        textures: renderer.info.memory.textures,
      } : null,
      events: mountedEventsSpec,
      presetSpec: mountedPresetSpec,
    };
  }

  let qaReadCanvas = null;
  let qaReadCtx = null;

  function sampleCanvasRoi(roi = [0.15, 0.12, 0.70, 0.72]) {
    const src = renderer?.domElement;
    if (!src || typeof document === "undefined") return null;
    const w = src.width;
    const h = src.height;
    if (!w || !h) return null;
    if (!qaReadCanvas) {
      qaReadCanvas = document.createElement("canvas");
      qaReadCtx = qaReadCanvas.getContext("2d", { willReadFrequently: true });
    }
    if (qaReadCanvas.width !== w || qaReadCanvas.height !== h) {
      qaReadCanvas.width = w;
      qaReadCanvas.height = h;
    }
    qaReadCtx.clearRect(0, 0, w, h);
    qaReadCtx.drawImage(src, 0, 0, w, h);
    const rx = Math.max(0, Math.min(w - 1, Math.floor((roi[0] ?? 0) * w)));
    const ry = Math.max(0, Math.min(h - 1, Math.floor((roi[1] ?? 0) * h)));
    const rw = Math.max(1, Math.min(w - rx, Math.floor((roi[2] ?? 1) * w)));
    const rh = Math.max(1, Math.min(h - ry, Math.floor((roi[3] ?? 1) * h)));
    const img = qaReadCtx.getImageData(rx, ry, rw, rh);
    return { width: rw, height: rh, fullWidth: w, fullHeight: h, data: img.data };
  }

  function renderAt(clipName, sec, useBloom) {
    if (useBloom !== undefined) setBloom(Boolean(useBloom));
    if (clipName && typeof ctx.seekClip === "function") {
      ctx.seekClip(clipName, sec, true);
    }
    renderFrame(0, sec, null);
    const gl = renderer?.getContext?.();
    const err = gl ? gl.getError() : 0;
    if (gl && err && err !== gl.NO_ERROR) glErrors.push(err);
    return { glError: err, clip: ctx.state?.clip || clipName || "", clipTime: ctx.state?.clipTime ?? sec, bloomEnabled };
  }

  if (typeof window !== "undefined") {
    window.__MAXA_VFX_QA__ = {
      setBloom,
      isBloomEnabled: () => bloomEnabled,
      seekClip: (c, t, p = true) => ctx.seekClip?.(c, t, p),
      renderAt,
      sampleCanvasRoi,
      getDiagnostics: getQaDiagnostics,
    };
  }

  function dispose() {
    if (typeof window !== "undefined" && window.__MAXA_VFX_QA__) {
      delete window.__MAXA_VFX_QA__;
    }
    clearVfxTimers();
    for (const h of presetsHandles) {
      try {
        h.dispose?.();
      } catch {}
    }
    presetsHandles.length = 0;
    for (const cb of disposeCallbacks) {
      try {
        cb();
      } catch {}
    }
    disposeCallbacks.clear();
    for (const sys of [...systems]) destroyParticles(sys);
    scene.remove(vfxRoot);
    scene.remove(batchedRenderer);
    if (dummy) {
      flashDummy(0);
      scene.remove(dummy);
      dummy.traverse((n) => {
        n.geometry?.dispose();
        n.material?.dispose?.();
      });
      dummy = null;
    }
    atlas.dispose();
    for (const t of texCache.values()) t.dispose();
    texCache.clear();
    for (const t of Object.values(bgTextures)) t.dispose();
    scene.background = null;
    depthTarget?.dispose();
    composer?.dispose();
    impactPass?.dispose?.();
  }

  const host = {
    vfxRoot,
    batchedRenderer,
    quarksLoader,
    atlas,
    depthShared,
    loadTexture,
    createParticles,
    destroyParticles,
    createBladeTracker,
    ensureDummy,
    setDummyVisible,
    flashDummy,
    shakeCamera,
    hitstop,
    getTimeScale,
    triggerImpactPost,
    clearImpactPost,
    collectCrossedCues,
    setSize,
    setBg,
    setBloom,
    setShadeMode,
    buildVfxUI,
    mountConfiguredPresets,
    onUpdate: (cb) => (updateCallbacks.add(cb), () => updateCallbacks.delete(cb)),
    onDispose: (cb) => (disposeCallbacks.add(cb), () => disposeCallbacks.delete(cb)),
    renderFrame,
    dispose,
  };
  return host;
}
