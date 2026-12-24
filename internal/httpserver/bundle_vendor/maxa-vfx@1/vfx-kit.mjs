// Generated from abilities/threejs/assets/vfx-kit/*.ts (zero dependencies beyond 'three')
import * as THREE from "three";

// --- Source: assets/vfx-kit/VfxTimeline.ts ---
/**
 * Deterministic VFX choreography timeline, easing curves, seeded PRNG,
 * and one-shot beat cue helpers. Compatible with pause, scrub, hitstop,
 * and deterministic Playwright screenshot baselines.
 */

export const clamp01 = (v        )         => Math.max(0, Math.min(1, v));

export const lerp = (a        , b        , t        )         => a + (b - a) * t;

export const remap = (x        , inMin        , inMax        )         =>
  inMax === inMin ? (x >= inMax ? 1 : 0) : clamp01((x - inMin) / (inMax - inMin));

export const smoothstep = (e0        , e1        , x        )         => {
  const t = remap(x, e0, e1);
  return t * t * (3 - 2 * t);
};

export const easeInQuad = (t        )         => {
  const c = clamp01(t);
  return c * c;
};

export const easeOutQuad = (t        )         => {
  const c = clamp01(t);
  return 1 - (1 - c) * (1 - c);
};

export const easeInCubic = (t        )         => {
  const c = clamp01(t);
  return c * c * c;
};

export const easeOutCubic = (t        )         => {
  const c = 1 - clamp01(t);
  return 1 - c * c * c;
};

export const easeOutExpo = (t        )         => {
  const c = clamp01(t);
  return c >= 1 ? 1 : 1 - Math.pow(2, -10 * c);
};

export const easeInExpo = (t        )         => {
  const c = clamp01(t);
  return c <= 0 ? 0 : Math.pow(2, 10 * c - 10);
};

export const easeOutBack = (t        )         => {
  const c1 = 1.70158;
  const c3 = c1 + 1;
  const x = clamp01(t) - 1;
  return 1 + c3 * x * x * x + c1 * x * x;
};

/**
 * Symmetric attack-hold-decay envelope in [0..1] over a local [start, end] window.
 */
export function pulseEnvelope(
  t        ,
  start        ,
  peakStart        ,
  peakEnd        ,
  end        ,
)         {
  if (t <= start || t >= end) return 0;
  if (t < peakStart) return smoothstep(start, peakStart, t);
  if (t <= peakEnd) return 1;
  return 1 - smoothstep(peakEnd, end, t);
}

/**
 * Deterministic LCG PRNG in [0, 1). Never use Math.random() inside VFX paths.
 */
export function createSeededRng(seed        )               {
  let state = seed | 0;
  return () => {
    state = (state * 1664525 + 1013904223) | 0;
    return ((state >>> 0) % 1_000_000) / 1_000_000;
  };
}

/**
 * Collects one-shot cues crossed between prevTime and currTime without firing
 * duplicates on pause, reverse scrub, or large discontinuity jumps.
 */
export function collectCrossedCues(
  cues                        ,
  prevTime        ,
  currTime        ,
  maxStep = 0.25,
)                {
  if (currTime <= prevTime || currTime - prevTime > maxStep) return [];
  const fired                = [];
  for (const cue of cues) {
    if (prevTime < cue.at && currTime >= cue.at) {
      fired.push(cue);
    }
  }
  return fired;
}
// --- Source: assets/vfx-kit/ProceduralVfxTextures.ts ---
/**
 * Startup-baked seamless procedural VFX texture suite (4 shared GPU textures,
 * zero external image fetches). Call createVfxTextureAtlas() once and share across
 * all effects; call atlas.dispose() on scene teardown.
 */

function hash2(ix        , iy        , seed        )         {
  let n = (ix * 374761393 + iy * 668265263 + seed * 1442695041) | 0;
  n = Math.imul(n ^ (n >>> 13), 1274126177);
  n = n ^ (n >>> 16);
  return (n >>> 0) / 4294967295;
}

function periodicNoise(x        , y        , px        , py        , seed        )         {
  const fx = Math.floor(x);
  const fy = Math.floor(y);
  const tx = x - fx;
  const ty = y - fy;
  const ux = tx * tx * (3 - 2 * tx);
  const uy = ty * ty * (3 - 2 * ty);

  const x0 = ((fx % px) + px) % px;
  const x1 = (x0 + 1) % px;
  const y0 = ((fy % py) + py) % py;
  const y1 = (y0 + 1) % py;

  const a = hash2(x0, y0, seed);
  const b = hash2(x1, y0, seed);
  const c = hash2(x0, y1, seed);
  const d = hash2(x1, y1, seed);

  return a + (b - a) * ux + (c - a) * uy + (a - b - c + d) * ux * uy;
}

function periodicFbm(
  u        ,
  v        ,
  basePx        ,
  basePy        ,
  octaves        ,
  seed        ,
)         {
  let sum = 0;
  let amp = 0.5;
  let norm = 0;
  let px = basePx;
  let py = basePy;
  for (let o = 0; o < octaves; o += 1) {
    sum += amp * periodicNoise(u * px, v * py, px, py, seed + o * 31);
    norm += amp;
    amp *= 0.5;
    px *= 2;
    py *= 2;
  }
  return sum / norm;
}

function periodicVoronoiEdge(u        , v        , px        , py        , seed        )         {
  const x = u * px;
  const y = v * py;
  const ix = Math.floor(x);
  const iy = Math.floor(y);

  let d1 = 10;
  let d2 = 10;
  for (let oy = -1; oy <= 1; oy += 1) {
    for (let ox = -1; ox <= 1; ox += 1) {
      const cx = (((ix + ox) % px) + px) % px;
      const cy = (((iy + oy) % py) + py) % py;
      const rx = hash2(cx, cy, seed);
      const ry = hash2(cx, cy, seed + 17);
      const dx = ix + ox + rx - x;
      const dy = iy + oy + ry - y;
      const dist = Math.sqrt(dx * dx + dy * dy);
      if (dist < d1) {
        d2 = d1;
        d1 = dist;
      } else if (dist < d2) {
        d2 = dist;
      }
    }
  }
  return Math.max(0, Math.min(1, 1.0 - (d2 - d1) * 2.5));
}

function finalizeDataTexture(
  data            ,
  size        ,
  wrap                ,
)                    {
  const tex = new THREE.DataTexture(data, size, size, THREE.RGBAFormat);
  tex.wrapS = wrap;
  tex.wrapT = wrap;
  tex.magFilter = THREE.LinearFilter;
  tex.minFilter = THREE.LinearMipmapLinearFilter;
  tex.generateMipmaps = true;
  tex.needsUpdate = true;
  return tex;
}

/**
 * Seamless 4-channel stylized VFX noise atlas:
 *  R = Domain-warped organic FBM (erosion, vortex wisps, plasma)
 *  G = 4:1 anisotropic painterly brushstroke streaks
 *  B = 8:1 crisp calligraphy / energy shred streaks
 *  A = Seamless Voronoi caustic ridges (domes, cracks, shields)
 */
export function createVfxNoiseAtlas(size = 320)                    {
  const data = new Uint8Array(size * size * 4);
  for (let y = 0; y < size; y += 1) {
    const v = y / size;
    for (let x = 0; x < size; x += 1) {
      const u = x / size;
      const wx = periodicFbm(u, v, 4, 4, 3, 11) - 0.5;
      const wy = periodicFbm(u, v, 4, 4, 3, 29) - 0.5;

      const rVal = periodicFbm(u + wx * 0.26, v + wy * 0.26, 5, 5, 4, 47);
      const gWarp = (periodicFbm(u, v, 3, 8, 2, 71) - 0.5) * 0.15;
      const gVal = periodicFbm(u + gWarp * 0.4, v + gWarp * 0.15, 3, 14, 4, 103);
      const bRaw = periodicFbm(u, v + wy * 0.08, 4, 24, 3, 157);
      const bVal = Math.max(0, Math.min(1, (bRaw - 0.27) * 2.15));
      const aVal = periodicVoronoiEdge(u + wx * 0.08, v + wy * 0.08, 7, 7, 211);

      const idx = (y * size + x) * 4;
      data[idx] = Math.round(rVal * 255);
      data[idx + 1] = Math.round(gVal * 255);
      data[idx + 2] = Math.round(bVal * 255);
      data[idx + 3] = Math.round(aVal * 255);
    }
  }
  return finalizeDataTexture(data, size, THREE.RepeatWrapping);
}

/**
 * Seamless divergence-free 2D curl-noise flowmap for 2-phase UV advection:
 *  RG = Signed velocity (dPsi/dy, -dPsi/dx) packed into [0..1]
 *  B  = Curl magnitude
 *  A  = Stream-function scalar
 */
export function createFlowmapTexture(size = 256)                    {
  const psi = new Float32Array(size * size);
  for (let y = 0; y < size; y += 1) {
    const v = y / size;
    for (let x = 0; x < size; x += 1) {
      psi[y * size + x] = periodicFbm(x / size, v, 4, 4, 4, 521);
    }
  }

  const data = new Uint8Array(size * size * 4);
  for (let y = 0; y < size; y += 1) {
    const ym = (y - 1 + size) % size;
    const yp = (y + 1) % size;
    for (let x = 0; x < size; x += 1) {
      const xm = (x - 1 + size) % size;
      const xp = (x + 1) % size;
      const dPsiDx = (psi[y * size + xp] - psi[y * size + xm]) * size * 0.14;
      const dPsiDy = (psi[yp * size + x] - psi[ym * size + x]) * size * 0.14;

      const vx = Math.max(-1, Math.min(1, dPsiDy));
      const vy = Math.max(-1, Math.min(1, -dPsiDx));
      const mag = Math.min(1, Math.sqrt(vx * vx + vy * vy));

      const idx = (y * size + x) * 4;
      data[idx] = Math.round((vx * 0.5 + 0.5) * 255);
      data[idx + 1] = Math.round((vy * 0.5 + 0.5) * 255);
      data[idx + 2] = Math.round(mag * 255);
      data[idx + 3] = Math.round(psi[y * size + x] * 255);
    }
  }
  return finalizeDataTexture(data, size, THREE.RepeatWrapping);
}

/**
 * Stylized painterly smoke puff texture:
 *  R = Top-lit directional shading
 *  G = Coarse billow FBM
 *  B = Fine erosion detail
 *  A = Soft radial silhouette mask
 */
export function createSmokePuffTexture(size = 256)                    {
  const data = new Uint8Array(size * size * 4);
  for (let y = 0; y < size; y += 1) {
    const ny = (y / size) * 2 - 1;
    const v = y / size;
    for (let x = 0; x < size; x += 1) {
      const nx = (x / size) * 2 - 1;
      const r = Math.sqrt(nx * nx + ny * ny);
      const u = x / size;

      const fbm = periodicFbm(u, v, 4, 4, 4, 313);
      const fbmFine = periodicFbm(u, v, 8, 8, 3, 409);

      const shape = Math.max(0, Math.min(1, (1.0 - r) * 1.18 + (fbm - 0.48) * 0.68));
      const topLit = Math.max(0, Math.min(1, 0.38 + (0.5 - ny * 0.48) * 0.48 + (fbmFine - 0.5) * 0.42));

      const idx = (y * size + x) * 4;
      data[idx] = Math.round(topLit * 255);
      data[idx + 1] = Math.round(fbm * 255);
      data[idx + 2] = Math.round(fbmFine * 255);
      data[idx + 3] = Math.round(shape * 255);
    }
  }
  return finalizeDataTexture(data, size, THREE.ClampToEdgeWrapping);
}

/**
 * Crisp 4-point concave diamond/star glint texture for sparks, embers, and motes.
 */
export function createStarGlintTexture(size = 128)                    {
  const data = new Uint8Array(size * size * 4);
  for (let y = 0; y < size; y += 1) {
    const ny = ((y + 0.5) / size) * 2 - 1;
    for (let x = 0; x < size; x += 1) {
      const nx = ((x + 0.5) / size) * 2 - 1;
      const r = Math.sqrt(nx * nx + ny * ny);
      const ax = Math.abs(nx);
      const ay = Math.abs(ny);

      const core = Math.exp(-r * r * 28.0);
      const spikeX = Math.exp(-ay * 18.0) * Math.max(0, 1.0 - ax * 1.04);
      const spikeY = Math.exp(-ax * 18.0) * Math.max(0, 1.0 - ay * 1.04);
      const spikes = Math.pow(Math.max(0.0001, Math.max(spikeX, spikeY)), 1.35) * 0.92;
      const halo = Math.exp(-r * r * 6.5) * 0.32 * Math.max(0, 1.0 - r);
      const edgeFade = Math.max(0, Math.min(1, (1.0 - r) * 4.5));

      const intensity = Math.max(0, Math.min(1, (core + spikes + halo) * edgeFade));
      const val = Math.round(intensity * 255);

      const idx = (y * size + x) * 4;
      data[idx] = val;
      data[idx + 1] = val;
      data[idx + 2] = val;
      data[idx + 3] = val;
    }
  }
  return finalizeDataTexture(data, size, THREE.ClampToEdgeWrapping);
}

export function createVfxTextureAtlas(mobile = false)                  {
  const noise = createVfxNoiseAtlas(mobile ? 256 : 320);
  const flowmap = createFlowmapTexture(mobile ? 192 : 256);
  const smokePuff = createSmokePuffTexture(mobile ? 192 : 256);
  const starGlint = createStarGlintTexture(128);
  return {
    noise,
    flowmap,
    smokePuff,
    starGlint,
    dispose() {
      noise.dispose();
      flowmap.dispose();
      smokePuff.dispose();
      starGlint.dispose();
    },
  };
}
// --- Source: assets/vfx-kit/VfxGeometry.ts ---
/**
 * Parametric, motion-aligned VFX geometries and zero-allocation dynamic
 * camera-facing strips (fractal lightning & ring-buffer weapon/socket trails).
 */

/**
 * Polar-mapped flat or cupped disc/ring.
 * U = normalized angle [0..1] (seamless), V = normalized radius [0..1].
 */
export function createPolarRingGeometry(
  innerR        ,
  outerR        ,
  thetaSegs = 96,
  radSegs = 12,
  cupHeight = 0,
)                       {
  const positions           = [];
  const uvs           = [];
  const indices           = [];

  for (let ir = 0; ir <= radSegs; ir += 1) {
    const v = ir / radSegs;
    const r = innerR + (outerR - innerR) * v;
    const y = cupHeight * v * v;
    for (let it = 0; it <= thetaSegs; it += 1) {
      const u = it / thetaSegs;
      const ang = u * Math.PI * 2;
      positions.push(Math.cos(ang) * r, y, Math.sin(ang) * r);
      uvs.push(u, v);
    }
  }

  const stride = thetaSegs + 1;
  for (let ir = 0; ir < radSegs; ir += 1) {
    for (let it = 0; it < thetaSegs; it += 1) {
      const a = ir * stride + it;
      const b = a + 1;
      const c = (ir + 1) * stride + it;
      const d = c + 1;
      indices.push(a, c, b, b, c, d);
    }
  }

  const geo = new THREE.BufferGeometry();
  geo.setAttribute('position', new THREE.Float32BufferAttribute(positions, 3));
  geo.setAttribute('uv', new THREE.Float32BufferAttribute(uvs, 2));
  geo.setIndex(indices);
  geo.computeVertexNormals();
  return geo;
}

/**
 * Sweeping 3D slash / helical energy ribbon with calligraphic width tapering and banking.
 * U runs [0..1] along arc length; V runs [0..1] across width.
 */
export function createArcRibbonGeometry({
  radiusStart = 2.0,
  radiusEnd = 2.0,
  width = 0.55,
  arcAngle = Math.PI * 1.65,
  yStart = 0.0,
  yEnd = 0.0,
  yArch = 0.0,
  bankAngle = 0.35,
  bankTwist = 0.0,
  segsU = 72,
  segsV = 4,
  widthTaper = 0.55,
}                   = {})                       {
  const positions           = [];
  const uvs           = [];
  const indices           = [];

  for (let iu = 0; iu <= segsU; iu += 1) {
    const u = iu / segsU;
    const theta = u * arcAngle;
    const r = radiusStart + (radiusEnd - radiusStart) * u;
    const cy = yStart + (yEnd - yStart) * u + Math.sin(u * Math.PI) * yArch;
    const cx = Math.cos(theta) * r;
    const cz = Math.sin(theta) * r;

    const radX = Math.cos(theta);
    const radZ = Math.sin(theta);
    const taper = 1.0 - widthTaper * Math.pow(Math.abs(u * 2.0 - 1.0), 2.2);
    const halfW = width * 0.5 * taper;

    const bank = bankAngle + bankTwist * (u - 0.5);
    const cosB = Math.cos(bank);
    const sinB = Math.sin(bank);
    const dirX = radX * cosB;
    const dirY = sinB;
    const dirZ = radZ * cosB;

    for (let iv = 0; iv <= segsV; iv += 1) {
      const v = iv / segsV;
      const offset = (v - 0.5) * 2.0 * halfW;
      positions.push(cx + dirX * offset, cy + dirY * offset, cz + dirZ * offset);
      uvs.push(u, v);
    }
  }

  const stride = segsV + 1;
  for (let iu = 0; iu < segsU; iu += 1) {
    for (let iv = 0; iv < segsV; iv += 1) {
      const a = iu * stride + iv;
      const b = a + 1;
      const c = (iu + 1) * stride + iv;
      const d = c + 1;
      indices.push(a, c, b, b, c, d);
    }
  }

  const geo = new THREE.BufferGeometry();
  geo.setAttribute('position', new THREE.Float32BufferAttribute(positions, 3));
  geo.setAttribute('uv', new THREE.Float32BufferAttribute(uvs, 2));
  geo.setIndex(indices);
  geo.computeVertexNormals();
  return geo;
}

/**
 * Conically flared shockwave ring oriented perpendicular to +Z (muzzle/thruster axis).
 */
export function createMuzzleRingGeometry(
  radius = 1.0,
  width = 0.42,
  arcAngle = Math.PI * 1.85,
  segsU = 64,
)                       {
  const geo = createArcRibbonGeometry({
    radiusStart: radius,
    radiusEnd: radius * 1.04,
    width,
    arcAngle,
    bankAngle: 0.95,
    segsU,
    segsV: 3,
    widthTaper: 0.72,
  });
  geo.rotateX(Math.PI / 2);
  return geo;
}

/**
 * Open-bottom cupola energy dome with slight base flare for depth-softened contact rims.
 */
export function createEnergyDomeGeometry(
  radius = 3.5,
  segsW = 64,
  segsH = 32,
)                       {
  const positions           = [];
  const normals           = [];
  const uvs           = [];
  const indices           = [];

  for (let ih = 0; ih <= segsH; ih += 1) {
    const v = ih / segsH;
    const phi = (1.0 - v) * (Math.PI * 0.495);
    const sinP = Math.sin(phi);
    const cosP = Math.cos(phi);
    const r = radius * (sinP * (1.0 + 0.05 * Math.pow(1.0 - v, 3.0)));
    const y = radius * 0.98 * cosP;

    for (let iw = 0; iw <= segsW; iw += 1) {
      const u = iw / segsW;
      const theta = u * Math.PI * 2;
      const cosT = Math.cos(theta);
      const sinT = Math.sin(theta);

      positions.push(cosT * r, y, sinT * r);
      normals.push(cosT * sinP, cosP, sinT * sinP);
      uvs.push(u, v);
    }
  }

  const stride = segsW + 1;
  for (let ih = 0; ih < segsH; ih += 1) {
    for (let iw = 0; iw < segsW; iw += 1) {
      const a = ih * stride + iw;
      const b = a + 1;
      const c = (ih + 1) * stride + iw;
      const d = c + 1;
      indices.push(a, b, c, b, d, c);
    }
  }

  const geo = new THREE.BufferGeometry();
  geo.setAttribute('position', new THREE.Float32BufferAttribute(positions, 3));
  geo.setAttribute('normal', new THREE.Float32BufferAttribute(normals, 3));
  geo.setAttribute('uv', new THREE.Float32BufferAttribute(uvs, 2));
  geo.setIndex(indices);
  return geo;
}

/**
 * Tapered open cylinder oriented from z=0 to z=+length for lasers, lances, and railguns.
 */
export function createBeamGeometry(
  length = 1.0,
  radiusStart = 0.09,
  radiusEnd = 0.16,
  radialSegs = 16,
  heightSegs = 20,
)                       {
  const geo = new THREE.CylinderGeometry(radiusEnd, radiusStart, length, radialSegs, heightSegs, true);
  geo.rotateX(Math.PI / 2);
  geo.translate(0, 0, length * 0.5);
  return geo;
}

/**
 * Twisting 3D helical energy ribbon wrapping around a beam along +Z.
 */
export function createBeamHelixGeometry(
  length = 1.0,
  radius = 0.24,
  turns = 3.2,
  width = 0.14,
  segsU = 64,
)                       {
  const positions           = [];
  const uvs           = [];
  const indices           = [];

  for (let iu = 0; iu <= segsU; iu += 1) {
    const u = iu / segsU;
    const z = u * length;
    const ang = u * Math.PI * 2 * turns;
    const r = radius * (0.45 + 0.75 * Math.sin(u * Math.PI));
    const cx = Math.cos(ang) * r;
    const cy = Math.sin(ang) * r;
    const nx = Math.cos(ang);
    const ny = Math.sin(ang);
    const hw = width * 0.5 * Math.sin(u * Math.PI);

    positions.push(cx - nx * hw, cy - ny * hw, z);
    uvs.push(u, 0);
    positions.push(cx + nx * hw, cy + ny * hw, z);
    uvs.push(u, 1);
  }

  for (let iu = 0; iu < segsU; iu += 1) {
    const a = iu * 2;
    indices.push(a, a + 2, a + 1, a + 1, a + 2, a + 3);
  }

  const geo = new THREE.BufferGeometry();
  geo.setAttribute('position', new THREE.Float32BufferAttribute(positions, 3));
  geo.setAttribute('uv', new THREE.Float32BufferAttribute(uvs, 2));
  geo.setIndex(indices);
  geo.computeVertexNormals();
  return geo;
}

/**
 * Flat-shaded razor shard geometry for crystal shatters, glass bursts, and sparks.
 */
export function createShardGeometry()                       {
  const geo = new THREE.OctahedronGeometry(0.5, 0);
  geo.scale(0.38, 1.0, 0.22);
  const flat = geo.toNonIndexed();
  geo.dispose();
  flat.computeVertexNormals();
  return flat;
}

/**
 * Flat-shaded rugged angular rock/debris chunk geometry for impacts and orbiters.
 */
export function createDebrisChunkGeometry()                       {
  const geo = new THREE.DodecahedronGeometry(0.45, 0);
  const pos = geo.attributes.position;
  for (let i = 0; i < pos.count; i += 1) {
    const x = pos.getX(i);
    const y = pos.getY(i);
    const z = pos.getZ(i);
    const n = 0.78 + 0.34 * Math.abs(Math.sin(x * 7.3 + y * 11.1 + z * 5.7));
    pos.setXYZ(i, x * n * 1.15, y * n * 0.62, z * n * 0.95);
  }
  const flat = geo.toNonIndexed();
  geo.dispose();
  flat.computeVertexNormals();
  return flat;
}

/**
 * Zero-allocation camera-facing jagged fractal lightning ribbon strip.
 * Pass quantized time `Math.floor(t * 24)` into `seed` for crisp 24fps stepped arcs.
 */
export function createLightningStrip(
  segments = 20,
  material                ,
)                        {
  const vertCount = (segments + 1) * 2;
  const positions = new Float32Array(vertCount * 3);
  const uvs = new Float32Array(vertCount * 2);
  const indices           = [];

  for (let i = 0; i <= segments; i += 1) {
    const u = i / segments;
    uvs[i * 4 + 0] = u;
    uvs[i * 4 + 1] = 0;
    uvs[i * 4 + 2] = u;
    uvs[i * 4 + 3] = 1;
    if (i < segments) {
      const a = i * 2;
      indices.push(a, a + 2, a + 1, a + 1, a + 2, a + 3);
    }
  }

  const geo = new THREE.BufferGeometry();
  const posAttr = new THREE.BufferAttribute(positions, 3);
  posAttr.setUsage(THREE.DynamicDrawUsage);
  geo.setAttribute('position', posAttr);
  geo.setAttribute('uv', new THREE.BufferAttribute(uvs, 2));
  geo.setIndex(indices);

  const mesh = new THREE.Mesh(geo, material);
  mesh.frustumCulled = false;

  const pts = Array.from({ length: segments + 1 }, () => new THREE.Vector3());
  const tmpDir = new THREE.Vector3();
  const tmpRight = new THREE.Vector3();
  const tmpUp = new THREE.Vector3();
  const tmpSeg = new THREE.Vector3();
  const tmpToCam = new THREE.Vector3();
  const tmpSide = new THREE.Vector3();

  function update(
    start               ,
    end               ,
    {
      cameraPos,
      seed = 1,
      jitter = 0.55,
      widthStart = 0.14,
      widthEnd = 0.04,
      archY = 0.0,
    }                        ,
  )       {
    tmpDir.subVectors(end, start);
    const len = tmpDir.length();
    if (len < 1e-4) {
      mesh.visible = false;
      return;
    }
    mesh.visible = true;
    tmpDir.divideScalar(len);

    if (Math.abs(tmpDir.y) < 0.92) {
      tmpRight.set(0, 1, 0).cross(tmpDir).normalize();
    } else {
      tmpRight.set(1, 0, 0).cross(tmpDir).normalize();
    }
    tmpUp.crossVectors(tmpDir, tmpRight).normalize();

    const rng = createSeededRng(seed);
    let driftR = 0;
    let driftU = 0;

    for (let i = 0; i <= segments; i += 1) {
      const u = i / segments;
      const env = Math.sin(u * Math.PI);
      if (i > 0 && i < segments) {
        driftR = driftR * 0.45 + (rng() - 0.5) * 2.0 * jitter;
        driftU = driftU * 0.45 + (rng() - 0.5) * 2.0 * jitter;
      } else {
        driftR = 0;
        driftU = 0;
      }
      pts[i]
        .lerpVectors(start, end, u)
        .addScaledVector(tmpRight, driftR * env)
        .addScaledVector(tmpUp, driftU * env);
      pts[i].y += archY * env;
    }

    for (let i = 0; i <= segments; i += 1) {
      const u = i / segments;
      const p = pts[i];
      if (i < segments) tmpSeg.subVectors(pts[i + 1], p);
      else tmpSeg.subVectors(p, pts[i - 1]);
      if (tmpSeg.lengthSq() < 1e-8) tmpSeg.copy(tmpDir);
      else tmpSeg.normalize();

      tmpToCam.subVectors(cameraPos, p);
      if (tmpToCam.lengthSq() < 1e-8) tmpToCam.set(0, 1, 0);
      else tmpToCam.normalize();

      tmpSide.crossVectors(tmpSeg, tmpToCam);
      if (tmpSide.lengthSq() < 1e-8) tmpSide.copy(tmpRight);
      else tmpSide.normalize();

      const hw = (widthStart + (widthEnd - widthStart) * u) * 0.5;
      const v0 = i * 6;
      positions[v0 + 0] = p.x - tmpSide.x * hw;
      positions[v0 + 1] = p.y - tmpSide.y * hw;
      positions[v0 + 2] = p.z - tmpSide.z * hw;
      positions[v0 + 3] = p.x + tmpSide.x * hw;
      positions[v0 + 4] = p.y + tmpSide.y * hw;
      positions[v0 + 5] = p.z + tmpSide.z * hw;
    }
    posAttr.needsUpdate = true;
  }

  return {
    mesh,
    update,
    dispose() {
      geo.dispose();
    },
  };
}

/**
 * Zero-allocation camera-facing ring-buffer trail for weapon swings, hands, missiles, and thrusters.
 * Call reset(origin) on teleport, respawn, or timeline scrub jumps to prevent stretching.
 */
export function createRibbonTrail(
  maxPoints = 20,
  material                ,
)                     {
  const count = Math.max(4, maxPoints);
  const positions = new Float32Array(count * 2 * 3);
  const uvs = new Float32Array(count * 2 * 2);
  const indices           = [];

  for (let i = 0; i < count; i += 1) {
    const u = i / (count - 1);
    uvs[i * 4 + 0] = u;
    uvs[i * 4 + 1] = 0;
    uvs[i * 4 + 2] = u;
    uvs[i * 4 + 3] = 1;
    if (i < count - 1) {
      const a = i * 2;
      indices.push(a, a + 2, a + 1, a + 1, a + 2, a + 3);
    }
  }

  const geo = new THREE.BufferGeometry();
  const posAttr = new THREE.BufferAttribute(positions, 3);
  posAttr.setUsage(THREE.DynamicDrawUsage);
  geo.setAttribute('position', posAttr);
  geo.setAttribute('uv', new THREE.BufferAttribute(uvs, 2));
  geo.setIndex(indices);

  const mesh = new THREE.Mesh(geo, material);
  mesh.frustumCulled = false;

  const history = Array.from({ length: count }, () => new THREE.Vector3());
  const tmpTan = new THREE.Vector3();
  const tmpToCam = new THREE.Vector3();
  const tmpSide = new THREE.Vector3();

  function reset(origin               )       {
    for (let i = 0; i < count; i += 1) history[i].copy(origin);
    for (let i = 0; i < count; i += 1) {
      const idx = i * 6;
      positions[idx + 0] = origin.x;
      positions[idx + 1] = origin.y;
      positions[idx + 2] = origin.z;
      positions[idx + 3] = origin.x;
      positions[idx + 4] = origin.y;
      positions[idx + 5] = origin.z;
    }
    posAttr.needsUpdate = true;
  }

  function push(headPos               , cameraPos               , headWidth = 0.22)       {
    for (let i = count - 1; i > 0; i -= 1) {
      history[i].copy(history[i - 1]);
    }
    history[0].copy(headPos);

    for (let i = 0; i < count; i += 1) {
      const u = i / (count - 1);
      const p = history[i];
      if (i === 0) tmpTan.subVectors(history[0], history[1]);
      else if (i === count - 1) tmpTan.subVectors(history[count - 2], history[count - 1]);
      else tmpTan.subVectors(history[i - 1], history[i + 1]);

      if (tmpTan.lengthSq() < 1e-8) tmpTan.set(0, 1, 0);
      else tmpTan.normalize();

      tmpToCam.subVectors(cameraPos, p);
      if (tmpToCam.lengthSq() < 1e-8) tmpToCam.set(0, 0, 1);
      else tmpToCam.normalize();

      tmpSide.crossVectors(tmpTan, tmpToCam);
      if (tmpSide.lengthSq() < 1e-8) tmpSide.set(1, 0, 0);
      else tmpSide.normalize();

      const hw = headWidth * 0.5 * (1.0 - u);
      const idx = i * 6;
      positions[idx + 0] = p.x - tmpSide.x * hw;
      positions[idx + 1] = p.y - tmpSide.y * hw;
      positions[idx + 2] = p.z - tmpSide.z * hw;
      positions[idx + 3] = p.x + tmpSide.x * hw;
      positions[idx + 4] = p.y + tmpSide.y * hw;
      positions[idx + 5] = p.z + tmpSide.z * hw;
    }
    posAttr.needsUpdate = true;
  }

  return {
    mesh,
    reset,
    push,
    dispose() {
      geo.dispose();
    },
  };
}
// --- Source: assets/vfx-kit/VfxShaders.ts ---
/**
 * NaN-safe, HDR-controlled stylized VFX ShaderMaterials with WebGL2 DepthTexture
 * soft particles & glowing scene-intersection contact rims.
 */

export const DEPTH_FADE_GLSL = /* glsl */ `
  uniform sampler2D tDepth;
  uniform vec2 uResolution;
  uniform float uCameraNear;
  uniform float uCameraFar;
  uniform float uHasDepth;

  float linearizeSceneDepth(float z) {
    float ndc = z * 2.0 - 1.0;
    return (2.0 * uCameraNear * uCameraFar) /
           max(0.0001, uCameraFar + uCameraNear - ndc * (uCameraFar - uCameraNear));
  }

  float getSceneDepthDiff() {
    if (uHasDepth < 0.5) return 99.0;
    vec2 suv = gl_FragCoord.xy / max(uResolution, vec2(1.0));
    float rawScene = texture2D(tDepth, suv).r;
    float sceneZ = linearizeSceneDepth(rawScene);
    float fragZ = linearizeSceneDepth(gl_FragCoord.z);
    return max(0.0, sceneZ - fragZ);
  }
`;

export function makeDepthUniforms(depthShared                             )                      {
  if (depthShared) {
    return {
      tDepth: depthShared.tDepth,
      uResolution: depthShared.uResolution,
      uCameraNear: depthShared.uCameraNear,
      uCameraFar: depthShared.uCameraFar,
      uHasDepth: depthShared.uHasDepth,
    };
  }
  return {
    tDepth: { value: null },
    uResolution: { value: new THREE.Vector2(1280, 720) },
    uCameraNear: { value: 0.1 },
    uCameraFar: { value: 160.0 },
    uHasDepth: { value: 0.0 },
  };
}

/**
 * Polar-twisted stylized ground vortex / shockwave disc with 2-phase curl flowmap advection
 * and hot dissolve rim. Pair with createPolarRingGeometry().
 */
export function createGroundVortexMaterial(
  noiseTex               ,
  {
    flowTex = null,
    colorOuter = '#064a5e',
    colorMid = '#16c892',
    colorInner = '#d8ea54',
    colorHot = '#f6ffe4',
    swirlTwist = 2.6,
    spinSpeed = 1.6,
    radialSpeed = 0.45,
    flowStrength = 0.14,
    noiseScaleU = 3.0,
    noiseScaleV = 1.8,
    innerFade = 0.08,
    outerFade = 0.96,
    serration = 0.22,
    hdrBoost = 1.25,
    additive = false,
  }                      = {},
)                       {
  return new THREE.ShaderMaterial({
    transparent: true,
    depthWrite: false,
    side: THREE.DoubleSide,
    blending: additive ? THREE.AdditiveBlending : THREE.NormalBlending,
    uniforms: {
      uNoise: { value: noiseTex },
      uFlow: { value: flowTex ?? noiseTex },
      uUseFlow: { value: flowTex ? 1.0 : 0.0 },
      uFlowStrength: { value: flowStrength },
      uTime: { value: 0 },
      uOpacity: { value: 1 },
      uDissolve: { value: 0 },
      uSwirlTwist: { value: swirlTwist },
      uSpinSpeed: { value: spinSpeed },
      uRadialSpeed: { value: radialSpeed },
      uScaleUV: { value: new THREE.Vector2(noiseScaleU, noiseScaleV) },
      uFades: { value: new THREE.Vector2(innerFade, outerFade) },
      uSerration: { value: serration },
      uHdrBoost: { value: hdrBoost },
      uColorOuter: { value: new THREE.Color(colorOuter) },
      uColorMid: { value: new THREE.Color(colorMid) },
      uColorInner: { value: new THREE.Color(colorInner) },
      uColorHot: { value: new THREE.Color(colorHot) },
    },
    vertexShader: /* glsl */ `
      varying vec2 vUv;
      void main() {
        vUv = uv;
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
      }
    `,
    fragmentShader: /* glsl */ `
      uniform sampler2D uNoise;
      uniform sampler2D uFlow;
      uniform float uUseFlow;
      uniform float uFlowStrength;
      uniform float uTime;
      uniform float uOpacity;
      uniform float uDissolve;
      uniform float uSwirlTwist;
      uniform float uSpinSpeed;
      uniform float uRadialSpeed;
      uniform vec2 uScaleUV;
      uniform vec2 uFades;
      uniform float uSerration;
      uniform float uHdrBoost;
      uniform vec3 uColorOuter;
      uniform vec3 uColorMid;
      uniform vec3 uColorInner;
      uniform vec3 uColorHot;
      varying vec2 vUv;

      void main() {
        if (uOpacity <= 0.001) discard;
        float angle = vUv.x;
        float rad = clamp(vUv.y, 0.0, 1.0);

        float twist = pow(max(0.0001, 1.0 - rad), 1.35) * uSwirlTwist;
        vec2 baseUV = vec2(angle * uScaleUV.x + twist - uTime * uSpinSpeed, rad * uScaleUV.y + uTime * uRadialSpeed);

        vec4 n1;
        if (uUseFlow > 0.5) {
          vec2 flowVec = (texture2D(uFlow, vec2(angle * 2.0, rad * 1.5)).rg * 2.0 - 1.0) * uFlowStrength;
          float fTime = uTime * 0.65;
          float p0 = fract(fTime);
          float p1 = fract(fTime + 0.5);
          float blend = abs(p0 * 2.0 - 1.0);
          n1 = mix(texture2D(uNoise, baseUV + flowVec * p0), texture2D(uNoise, baseUV + flowVec * p1), blend);
        } else {
          n1 = texture2D(uNoise, baseUV);
        }

        vec2 warpUV = vec2(
          angle * (uScaleUV.x * 1.5) + twist * 1.3 - uTime * (uSpinSpeed * 1.25) + (n1.r - 0.5) * 0.24,
          rad * (uScaleUV.y * 1.35) - uTime * (uRadialSpeed * 0.6) + (n1.g - 0.5) * 0.16
        );
        vec4 n2 = texture2D(uNoise, warpUV);

        float rDist = rad + (n2.g - 0.45) * uSerration + (n1.b - 0.4) * (uSerration * 0.65);
        float radialMask = smoothstep(uFades.x, uFades.x + 0.14, rDist) *
                           (1.0 - smoothstep(uFades.y - 0.18, uFades.y, rDist));

        float energy = clamp(n1.r * 0.42 + n2.g * 0.36 + n1.b * 0.32, 0.0, 1.0) * radialMask;
        float mask = smoothstep(uDissolve, uDissolve + 0.16, energy);
        float erodeEdge = smoothstep(uDissolve, uDissolve + 0.04, energy) *
                          (1.0 - smoothstep(uDissolve + 0.04, uDissolve + 0.16, energy));

        vec3 col = mix(uColorOuter, uColorMid, smoothstep(0.14, 0.48, energy));
        col = mix(col, uColorInner, smoothstep(0.48, 0.78, energy));
        col = mix(col, uColorHot * uHdrBoost, smoothstep(0.78, 0.96, energy));
        col += uColorHot * erodeEdge * uHdrBoost * 0.85;

        float alpha = clamp(mask * uOpacity, 0.0, 1.0);
        if (alpha < 0.01) discard;
        gl_FragColor = vec4(col, alpha);
      }
    `,
  });
}

/**
 * Calligraphic sweeping ribbon shader for melee slashes, weapon trails, and energy arcs.
 */
export function createEnergyRibbonMaterial(
  noiseTex               ,
  {
    colorOuter = '#0a5e78',
    colorMid = '#22e4c8',
    colorHot = '#f4ffea',
    scrollSpeed = 2.4,
    hdrBoost = 1.45,
    additive = true,
  }                      = {},
)                       {
  return new THREE.ShaderMaterial({
    transparent: true,
    depthWrite: false,
    side: THREE.DoubleSide,
    blending: additive ? THREE.AdditiveBlending : THREE.NormalBlending,
    uniforms: {
      uNoise: { value: noiseTex },
      uTime: { value: 0 },
      uOpacity: { value: 1 },
      uDissolve: { value: 0 },
      uScrollSpeed: { value: scrollSpeed },
      uHdrBoost: { value: hdrBoost },
      uColorOuter: { value: new THREE.Color(colorOuter) },
      uColorMid: { value: new THREE.Color(colorMid) },
      uColorHot: { value: new THREE.Color(colorHot) },
    },
    vertexShader: /* glsl */ `
      varying vec2 vUv;
      void main() {
        vUv = uv;
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
      }
    `,
    fragmentShader: /* glsl */ `
      uniform sampler2D uNoise;
      uniform float uTime;
      uniform float uOpacity;
      uniform float uDissolve;
      uniform float uScrollSpeed;
      uniform float uHdrBoost;
      uniform vec3 uColorOuter;
      uniform vec3 uColorMid;
      uniform vec3 uColorHot;
      varying vec2 vUv;

      void main() {
        if (uOpacity <= 0.001) discard;
        vec2 uv1 = vec2(vUv.x * 2.2 - uTime * uScrollSpeed, vUv.y * 1.15);
        vec4 n = texture2D(uNoise, uv1);

        float endFade = smoothstep(0.0, 0.14, vUv.x) * (1.0 - smoothstep(0.76, 1.0, vUv.x));
        float crossCenter = 1.0 - abs(vUv.y * 2.0 - 1.0);
        float coreBand = pow(max(0.0001, crossCenter), 1.65);

        float energy = clamp((coreBand * 0.72 + n.g * 0.35 + n.b * 0.25) * endFade, 0.0, 1.0);
        float mask = smoothstep(uDissolve, uDissolve + 0.18, energy);

        vec3 col = mix(uColorOuter, uColorMid, smoothstep(0.18, 0.56, energy));
        col = mix(col, uColorHot * uHdrBoost, smoothstep(0.56, 0.88, energy));

        float alpha = clamp(mask * uOpacity, 0.0, 1.0);
        if (alpha < 0.01) discard;
        gl_FragColor = vec4(col, alpha);
      }
    `,
  });
}

/**
 * Depth-softened translucent forcefield / shield / barrier dome with glowing floor contact rim.
 */
export function createEnergyDomeMaterial(
  noiseTex               ,
  {
    depthShared = null,
    colorBase = '#0b4a68',
    colorRim = '#24e8d4',
    colorHot = '#f0fff8',
    fresnelPower = 2.4,
    contactWidth = 0.65,
    hdrBoost = 1.5,
  }                    = {},
)                       {
  return new THREE.ShaderMaterial({
    transparent: true,
    depthWrite: false,
    side: THREE.DoubleSide,
    blending: THREE.NormalBlending,
    uniforms: {
      ...makeDepthUniforms(depthShared),
      uNoise: { value: noiseTex },
      uTime: { value: 0 },
      uOpacity: { value: 1 },
      uFresnelPower: { value: fresnelPower },
      uContactWidth: { value: contactWidth },
      uHdrBoost: { value: hdrBoost },
      uColorBase: { value: new THREE.Color(colorBase) },
      uColorRim: { value: new THREE.Color(colorRim) },
      uColorHot: { value: new THREE.Color(colorHot) },
    },
    vertexShader: /* glsl */ `
      varying vec2 vUv;
      varying vec3 vNormalW;
      varying vec3 vViewDir;
      void main() {
        vUv = uv;
        vec4 wp = modelMatrix * vec4(position, 1.0);
        vNormalW = normalize(mat3(modelMatrix) * normal + vec3(1e-5));
        vViewDir = normalize(cameraPosition - wp.xyz + vec3(1e-5));
        gl_Position = projectionMatrix * viewMatrix * wp;
      }
    `,
    fragmentShader: /* glsl */ `
      ${DEPTH_FADE_GLSL}
      uniform sampler2D uNoise;
      uniform float uTime;
      uniform float uOpacity;
      uniform float uFresnelPower;
      uniform float uContactWidth;
      uniform float uHdrBoost;
      uniform vec3 uColorBase;
      uniform vec3 uColorRim;
      uniform vec3 uColorHot;

      varying vec2 vUv;
      varying vec3 vNormalW;
      varying vec3 vViewDir;

      void main() {
        if (uOpacity <= 0.001) discard;
        float ndotv = clamp(abs(dot(normalize(vNormalW + vec3(1e-5)), normalize(vViewDir + vec3(1e-5)))), 0.0, 1.0);
        float fresnel = pow(max(0.0001, 1.0 - ndotv), uFresnelPower);

        vec4 n1 = texture2D(uNoise, vec2(vUv.x * 3.0 - uTime * 0.25, vUv.y * 2.0 + uTime * 0.18));
        float caustics = smoothstep(0.45, 0.92, n1.a);

        float depthDiff = getSceneDepthDiff();
        float contactRim = (1.0 - smoothstep(0.0, max(0.01, uContactWidth), depthDiff)) * step(0.5, uHasDepth);
        float baseRim = (1.0 - smoothstep(0.0, 0.12, vUv.y)) * 0.55;
        float seam = max(contactRim, baseRim);

        vec3 col = mix(uColorBase, uColorRim * 1.25, clamp(fresnel + caustics * 0.45, 0.0, 1.0));
        col += uColorHot * (seam * 1.35 + fresnel * caustics * 0.65) * uHdrBoost;

        float alpha = clamp((0.18 + fresnel * 0.68 + caustics * 0.22 + seam * 0.7) * uOpacity, 0.0, 1.0);
        if (alpha < 0.01) discard;
        gl_FragColor = vec4(col, alpha);
      }
    `,
  });
}

/**
 * Depth-softened painterly cel-smoke material. Eliminates hard floor/wall plane clipping.
 */
export function createSoftSmokeMaterial(
  smokeTex               ,
  {
    depthShared = null,
    colorShadow = '#1a2030',
    colorLit = '#6b7e98',
    softRange = 0.85,
  }                   = {},
)                       {
  return new THREE.ShaderMaterial({
    transparent: true,
    depthWrite: false,
    side: THREE.DoubleSide,
    uniforms: {
      ...makeDepthUniforms(depthShared),
      uSmoke: { value: smokeTex },
      uOpacity: { value: 1 },
      uDissolve: { value: 0 },
      uSoftRange: { value: softRange },
      uColorShadow: { value: new THREE.Color(colorShadow) },
      uColorLit: { value: new THREE.Color(colorLit) },
    },
    vertexShader: /* glsl */ `
      varying vec2 vUv;
      void main() {
        vUv = uv;
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
      }
    `,
    fragmentShader: /* glsl */ `
      ${DEPTH_FADE_GLSL}
      uniform sampler2D uSmoke;
      uniform float uOpacity;
      uniform float uDissolve;
      uniform float uSoftRange;
      uniform vec3 uColorShadow;
      uniform vec3 uColorLit;
      varying vec2 vUv;

      void main() {
        if (uOpacity <= 0.001) discard;
        vec4 s = texture2D(uSmoke, vUv);
        float shape = smoothstep(uDissolve, uDissolve + 0.24, s.a);
        float softFade = smoothstep(0.0, max(0.01, uSoftRange), getSceneDepthDiff());
        float alpha = clamp(shape * softFade * uOpacity, 0.0, 1.0);
        if (alpha < 0.01) discard;
        vec3 col = mix(uColorShadow, uColorLit, smoothstep(0.22, 0.78, s.r));
        gl_FragColor = vec4(col, alpha);
      }
    `,
  });
}

/**
 * Texture-free procedural SDF emitter sigil / targeting reticle quad shader (6 styles).
 */
export function createSdfSigilMaterial({
  style = 0,
  coreColor = '#fff6dc',
  primaryColor = '#24e8d0',
  secondaryColor = '#6898ff',
  spinDir = 1.0,
}                  = {})                       {
  return new THREE.ShaderMaterial({
    transparent: true,
    depthWrite: false,
    side: THREE.DoubleSide,
    blending: THREE.AdditiveBlending,
    uniforms: {
      uTime: { value: 0 },
      uIntensity: { value: 1 },
      uStyle: { value: style },
      uSpinDir: { value: spinDir },
      uCoreColor: { value: new THREE.Color(coreColor) },
      uPrimaryColor: { value: new THREE.Color(primaryColor) },
      uSecondaryColor: { value: new THREE.Color(secondaryColor) },
    },
    vertexShader: /* glsl */ `
      varying vec2 vUv;
      void main() {
        vUv = uv;
        gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
      }
    `,
    fragmentShader: /* glsl */ `
      uniform float uTime;
      uniform float uIntensity;
      uniform float uStyle;
      uniform float uSpinDir;
      uniform vec3 uCoreColor;
      uniform vec3 uPrimaryColor;
      uniform vec3 uSecondaryColor;
      varying vec2 vUv;

      float sdPolygon(vec2 p, float r, float n) {
        float a = atan(p.y, p.x);
        float seg = 6.2831853 / n;
        return cos(floor(0.5 + a / seg) * seg - a) * length(p) - r;
      }

      float glowLine(float d, float sharp) {
        float x = d * sharp;
        return exp(-(x * x));
      }

      void main() {
        if (uIntensity <= 0.001) discard;
        vec2 p = (vUv - 0.5) * 2.0;
        float r = length(p);
        if (r > 1.02) discard;

        float a0 = atan(p.y, p.x);
        float rot1 = uTime * 2.0 * uSpinDir;
        float rot2 = -uTime * 2.9 * uSpinDir;
        vec2 p1 = vec2(p.x * cos(rot1) - p.y * sin(rot1), p.x * sin(rot1) + p.y * cos(rot1));
        vec2 p2 = vec2(p.x * cos(rot2) - p.y * sin(rot2), p.x * sin(rot2) + p.y * cos(rot2));

        float line = 0.0;
        float accent = 0.0;

        if (uStyle < 0.5) {
          // 0: Hexagonal accelerator / prism ring
          line = glowLine(abs(sdPolygon(p1, 0.72, 6.0)), 26.0) * 1.1 +
                 glowLine(abs(sdPolygon(p2, 0.48, 6.0)), 30.0) * 0.85 +
                 glowLine(r - 0.88, 28.0) * 0.7;
          accent = smoothstep(0.92, 0.99, cos(atan(p1.y, p1.x) * 6.0)) *
                   smoothstep(0.46, 0.52, r) * (1.0 - smoothstep(0.84, 0.92, r)) * 1.2;
        } else if (uStyle < 1.5) {
          // 1: Clockwork / astrolabe dial
          float teeth = smoothstep(0.45, 0.75, cos(atan(p1.y, p1.x) * 12.0)) *
                        smoothstep(0.78, 0.82, r) * (1.0 - smoothstep(0.90, 0.94, r));
          line = glowLine(r - 0.82, 32.0) + glowLine(r - 0.60, 34.0) * 0.85 + teeth * 0.95;
          accent = (exp(-abs(p2.x) * 38.0) + exp(-abs(p2.y) * 38.0)) * (1.0 - smoothstep(0.42, 0.58, r));
        } else if (uStyle < 2.5) {
          // 2: Interlocking arcane star / runic seal
          line = (glowLine(abs(sdPolygon(p1, 0.64, 3.0)), 28.0) +
                  glowLine(abs(sdPolygon(-p1, 0.64, 3.0)), 28.0)) * 0.95 +
                 glowLine(r - 0.86, 30.0) * 0.9;
          accent = smoothstep(0.70, 0.95, sin(atan(p2.y, p2.x) * 16.0) * cos(atan(p2.y, p2.x) * 5.0)) *
                   smoothstep(0.68, 0.74, r) * (1.0 - smoothstep(0.80, 0.85, r)) * 1.15;
        } else if (uStyle < 3.5) {
          // 3: High-voltage harmonic waveform ring
          float waveR = 0.68 + 0.10 * sin(a0 * 8.0 + uTime * 8.0 * uSpinDir);
          line = glowLine(r - waveR, 28.0) * 1.2 + glowLine(r - 0.88, 30.0) * 0.65;
          accent = glowLine(r - 0.36, 26.0) * (0.5 + 0.5 * cos(a0 * 12.0 - uTime * 10.0));
        } else if (uStyle < 4.5) {
          // 4: Void eclipse corona ring
          float corona = glowLine(r - 0.64, 18.0) * (0.75 + 0.35 * sin(a0 * 5.0 + uTime * 5.0));
          line = corona * 1.25 + glowLine(r - 0.88, 24.0) * 0.6;
          accent = glowLine(r - 0.52, 26.0) * 1.1;
        } else {
          // 5: 90-degree orthogonal cyber reticle
          vec2 ap = abs(p);
          float boxOuter = max(ap.x, ap.y);
          float cornerMask = step(0.45, min(ap.x, ap.y));
          line = glowLine(boxOuter - 0.78, 30.0) * (0.35 + 0.85 * cornerMask) +
                 glowLine(boxOuter - 0.44, 32.0) * 0.7;
          accent = (exp(-abs(p.x) * 42.0) + exp(-abs(p.y) * 42.0)) *
                   smoothstep(0.24, 0.30, r) * (1.0 - smoothstep(0.82, 0.88, r));
        }

        float edgeFade = 1.0 - smoothstep(0.92, 1.0, r);
        vec3 col = uPrimaryColor * line * 1.2 + uSecondaryColor * accent * 1.3 +
                   uCoreColor * max(line, accent) * 0.45;
        float alpha = clamp((line + accent) * edgeFade * uIntensity, 0.0, 1.0);
        if (alpha < 0.01) discard;
        gl_FragColor = vec4(col * uIntensity, alpha);
      }
    `,
  });
}

/**
 * Curated MIT GLSL building blocks adapted from gokayfem/shader-skills (MIT License):
 * procedural hashes, noise/FBM/curl, domain warping, 2D SDFs/shaping, and perceptual
 * Oklab/blackbody color ramps. Hardened for HDR bloom NaN-safety and Three.js WebGL2.
 */

export const VFX_HASH_GLSL = /* glsl */ `
#ifndef VFX_HASH_GLSL_DEFINED
#define VFX_HASH_GLSL_DEFINED
#ifndef VFX_PI
#define VFX_PI 3.14159265358979
#define VFX_TAU 6.28318530717959
#endif

// SwiftShader-safe normalized 2D rotation matrix (shader-skills common.glsl)
mat2 vfxRot2(float a) {
  vec2 cs = normalize(vec2(cos(a), sin(a)) + vec2(1e-5, 0.0));
  return mat2(cs.x, cs.y, -cs.y, cs.x);
}

// Sine-free float lattice hashes (portable across GLSL1 ShaderMaterial & GLSL3)
float vfxHash12(vec2 p) {
  vec3 p3 = fract(vec3(floor(p).xyx) * 0.1031);
  p3 += dot(p3, p3.yzx + 33.33);
  return fract((p3.x + p3.y) * p3.z);
}

vec2 vfxHash22(vec2 p) {
  vec3 p3 = fract(vec3(floor(p).xyx) * vec3(0.1031, 0.1030, 0.0973));
  p3 += dot(p3, p3.yzx + 33.33);
  return fract((p3.xx + p3.yz) * p3.zy);
}
#endif
`;

/**
 * Bit-exact integer PCG hashes from shader-skills hash.glsl (requires THREE.GLSL3).
 */
export const VFX_PCG_HASH_GLSL3 = /* glsl */ `
uint vfxPcgHash(uint v) {
  uint state = v * 747796405u + 2891336453u;
  uint word = ((state >> ((state >> 28u) + 4u)) ^ state) * 277803737u;
  return (word >> 22u) ^ word;
}

uvec3 vfxPcg3d(uvec3 v) {
  v = v * 1664525u + 1013904223u;
  v.x += v.y * v.z;
  v.y += v.z * v.x;
  v.z += v.x * v.y;
  v ^= v >> 16u;
  v.x += v.y * v.z;
  v.y += v.z * v.x;
  v.z += v.x * v.y;
  return v;
}

float vfxHash12Glsl3(vec2 p) {
  uvec2 q = uvec2(ivec2(floor(p)));
  return float(vfxPcgHash(q.x + vfxPcgHash(q.y)) >> 8u) * (1.0 / 16777216.0);
}

vec2 vfxHash22Glsl3(vec2 p) {
  ivec2 q = ivec2(floor(p));
  uvec3 h = vfxPcg3d(uvec3(uint(q.x), uint(q.y), 0x2545u));
  return vec2(h.xy >> 8u) * (1.0 / 16777216.0);
}
`;

export const VFX_NOISE_GLSL = /* glsl */ `
#ifndef VFX_NOISE_GLSL_DEFINED
#define VFX_NOISE_GLSL_DEFINED
${VFX_HASH_GLSL}

vec2 vfxQuinticFade(vec2 f) {
  return f * f * f * (f * (f * 6.0 - 15.0) + 10.0);
}

vec2 vfxQuinticFadeDeriv(vec2 f) {
  return 30.0 * f * f * (f * (f - 2.0) + 1.0);
}

vec2 vfxLatticeGradient(vec2 cell) {
  float a = VFX_TAU * vfxHash12(cell);
  return vec2(cos(a), sin(a));
}

// 2D gradient noise with analytic derivatives: vec3(value, d/dx, d/dy)
vec3 vfxGradientNoiseD(vec2 p) {
  vec2 i = floor(p);
  vec2 f = fract(p);
  vec2 u = vfxQuinticFade(f);
  vec2 du = vfxQuinticFadeDeriv(f);
  vec2 ga = vfxLatticeGradient(i);
  vec2 gb = vfxLatticeGradient(i + vec2(1.0, 0.0));
  vec2 gc = vfxLatticeGradient(i + vec2(0.0, 1.0));
  vec2 gd = vfxLatticeGradient(i + vec2(1.0, 1.0));
  float va = dot(ga, f);
  float vb = dot(gb, f - vec2(1.0, 0.0));
  float vc = dot(gc, f - vec2(0.0, 1.0));
  float vd = dot(gd, f - vec2(1.0, 1.0));
  float k = va - vb - vc + vd;
  float value = va + u.x * (vb - va) + u.y * (vc - va) + u.x * u.y * k;
  vec2 deriv = ga + u.x * (gb - ga) + u.y * (gc - ga) + u.x * u.y * (ga - gb - gc + gd)
             + du * (vec2(vb - va, vc - va) + u.yx * k);
  return vec3(value, deriv);
}

float vfxGradientNoise(vec2 p) {
  return vfxGradientNoiseD(p).x;
}

// 2D simplex noise with analytic gradient: vec3(value in [-1,1], d/dx, d/dy)
vec3 vfxSimplexNoiseD(vec2 p, float rotation) {
  float SKEW = 0.36602540378;
  float UNSKEW = 0.21132486541;
  vec2 cell = floor(p + (p.x + p.y) * SKEW);
  vec2 d0 = p - cell + (cell.x + cell.y) * UNSKEW;
  vec2 o = (d0.x > d0.y) ? vec2(1.0, 0.0) : vec2(0.0, 1.0);
  vec2 d1 = d0 - o + UNSKEW;
  vec2 d2 = d0 - 1.0 + 2.0 * UNSKEW;
  mat2 spin = vfxRot2(rotation);

  vec2 g0 = spin * vfxLatticeGradient(cell);
  vec2 g1 = spin * vfxLatticeGradient(cell + o);
  vec2 g2 = spin * vfxLatticeGradient(cell + 1.0);

  float t0 = max(0.5 - dot(d0, d0), 0.0);
  float t1 = max(0.5 - dot(d1, d1), 0.0);
  float t2 = max(0.5 - dot(d2, d2), 0.0);
  float t03 = t0 * t0 * t0;
  float t13 = t1 * t1 * t1;
  float t23 = t2 * t2 * t2;

  float gd0 = dot(g0, d0);
  float gd1 = dot(g1, d1);
  float gd2 = dot(g2, d2);

  float val = t03 * t0 * gd0 + t13 * t1 * gd1 + t23 * t2 * gd2;
  vec2 grad = (t03 * t0 * g0 - 8.0 * t03 * gd0 * d0)
            + (t13 * t1 * g1 - 8.0 * t13 * gd1 * d1)
            + (t23 * t2 * g2 - 8.0 * t23 * gd2 * d2);
  return 99.2 * vec3(val, grad);
}

float vfxFbm(vec2 p, int octaves) {
  mat2 octaveRotation = mat2(0.8, 0.6, -0.6, 0.8);
  float sum = 0.0;
  float amp = 1.0;
  float norm = 0.0;
  for (int i = 0; i < 8; i++) {
    if (i >= octaves) break;
    sum += amp * vfxGradientNoise(p);
    norm += amp;
    amp *= 0.5;
    p = 2.01 * (octaveRotation * p) + vec2(17.13, -3.71);
  }
  return 1.4 * sum / max(norm, 1e-6);
}

float vfxRidgedFbm(vec2 p, int octaves) {
  mat2 octaveRotation = mat2(0.8, 0.6, -0.6, 0.8);
  float sum = 0.0;
  float amp = 0.5;
  float weight = 1.0;
  float norm = 0.0;
  for (int i = 0; i < 8; i++) {
    if (i >= octaves) break;
    float n = 1.0 - abs(vfxGradientNoise(p) * 1.4);
    n = n * n;
    sum += amp * n * weight;
    norm += amp;
    weight = clamp(n * 2.0, 0.0, 1.0);
    amp *= 0.5;
    p = 2.01 * (octaveRotation * p) + vec2(17.13, -3.71);
  }
  return sum / max(norm, 1e-6);
}

float vfxBillowFbm(vec2 p, int octaves) {
  mat2 octaveRotation = mat2(0.8, 0.6, -0.6, 0.8);
  float sum = 0.0;
  float amp = 0.5;
  float weight = 1.0;
  float norm = 0.0;
  for (int i = 0; i < 8; i++) {
    if (i >= octaves) break;
    float n = abs(vfxGradientNoise(p) * 1.4);
    n = n * (2.0 - n);
    sum += amp * n * weight;
    norm += amp;
    weight = clamp(n * 1.5, 0.0, 1.0);
    amp *= 0.5;
    p = 2.01 * (octaveRotation * p) + vec2(17.13, -3.71);
  }
  return sum / max(norm, 1e-6);
}

vec2 vfxCurlNoise2D(vec2 p) {
  vec3 n = vfxGradientNoiseD(p);
  return vec2(n.z, -n.y);
}
#endif
`;

export const VFX_DOMAIN_WARP_GLSL = /* glsl */ `
// Uses floor(x + 0.5) instead of round() to avoid -0.0 / half-integer driver drift.
vec2 vfxDomRepeatId(vec2 p, vec2 s) {
  return floor(p / max(s, vec2(1e-5)) + 0.5);
}

vec2 vfxDomRepeat(vec2 p, vec2 s) {
  return p - s * floor(p / max(s, vec2(1e-5)) + 0.5);
}

vec2 vfxDomPolar(vec2 p, float n) {
  if (dot(p, p) < 1e-12) return p;
  float sector = VFX_TAU / max(n, 1.0);
  float id = floor(atan(p.y, p.x) / sector + 0.5);
  return vfxRot2(-id * sector) * p;
}

float vfxDomPolarId(vec2 p, float n) {
  if (dot(p, p) < 1e-12) return 0.0;
  float sector = VFX_TAU / max(n, 1.0);
  return mod(floor(atan(p.y, p.x) / sector + 0.5), max(n, 1.0));
}

vec3 vfxDomTwist(vec3 p, float k) {
  vec2 xz = vfxRot2(k * p.y) * p.xz;
  return vec3(xz.x, p.y, xz.y);
}

// Two-level domain warp (shader-skills noise.glsl; requires VFX_NOISE_GLSL)
float vfxWarpedFbm(vec2 p, float strength, int octaves, out vec2 q, out vec2 r) {
  q = vec2(vfxFbm(p, octaves), vfxFbm(p + vec2(3.1, 7.4), octaves));
  r = vec2(
    vfxFbm(p + strength * q + vec2(9.7, 2.6), octaves),
    vfxFbm(p + strength * q + vec2(6.3, 1.9), octaves)
  );
  return vfxFbm(p + strength * r, octaves);
}
`;

export const VFX_SDF2D_GLSL = /* glsl */ `
float vfxSdCircle(vec2 p, float r) {
  return length(p) - r;
}

float vfxSdBox(vec2 p, vec2 b) {
  vec2 d = abs(p) - b;
  return length(max(d, 0.0)) + min(max(d.x, d.y), 0.0);
}

float vfxSdSegment(vec2 p, vec2 a, vec2 b) {
  vec2 pa = p - a;
  vec2 ba = b - a;
  float h = clamp(dot(pa, ba) / max(dot(ba, ba), 1e-6), 0.0, 1.0);
  return length(pa - ba * h);
}

float vfxSdArc(vec2 p, vec2 sc, float ra, float rb) {
  p.x = abs(p.x);
  return ((sc.y * p.x > sc.x * p.y) ? length(p - sc * ra) : abs(length(p) - ra)) - rb;
}

float vfxSdVesica(vec2 p, float r, float d) {
  p = abs(p);
  float b = sqrt(max(r * r - d * d, 0.0));
  return ((p.y - b) * d > p.x * b) ? length(p - vec2(0.0, b)) : length(p - vec2(-d, 0.0)) - r;
}

float vfxSdMoon(vec2 p, float d, float ra, float rb) {
  p.y = abs(p.y);
  float denom = max(2.0 * abs(d), 1e-5) * sign(d + 1e-7);
  float a = (ra * ra - rb * rb + d * d) / denom;
  float b = sqrt(max(ra * ra - a * a, 0.0));
  if (d * (p.x * b - p.y * a) > d * d * max(b - p.y, 0.0)) return length(p - vec2(a, b));
  return max(length(p) - ra, -(length(p - vec2(d, 0.0)) - rb));
}

float vfxSdStar(vec2 p, float r, int n, float m) {
  float nf = float(max(n, 3));
  float an = 3.14159265358979 / nf;
  float en = 3.14159265358979 / max(m, 2.0);
  vec2 acs = vec2(cos(an), sin(an));
  vec2 ecs = vec2(cos(en), sin(en));
  float len = length(p);
  if (len < 1e-6) return -r * acs.x;
  float bn = mod(atan(p.x, p.y), 2.0 * an) - an;
  p = len * vec2(cos(bn), abs(sin(bn)));
  p -= r * acs;
  p += ecs * clamp(-dot(p, ecs), 0.0, r * acs.y / max(ecs.y, 1e-5));
  return length(p) * sign(p.x);
}

float vfxCubicPulse(float c, float w, float x) {
  x = abs(x - c);
  if (x > w) return 0.0;
  x /= max(w, 1e-5);
  return 1.0 - x * x * (3.0 - 2.0 * x);
}

float vfxExpImpulse(float x, float k) {
  float h = k * x;
  return h * exp(1.0 - h);
}

float vfxParabola(float x, float k) {
  float cx = clamp(x, 0.0, 1.0);
  return pow(max(0.0001, 4.0 * cx * (1.0 - cx)), k);
}
`;

export const VFX_COLOR_RAMP_GLSL = /* glsl */ `
vec3 vfxSrgbToLinear(vec3 c) {
  vec3 sc = max(c, 0.0);
  return mix(sc / 12.92, pow(max(vec3(0.0001), (sc + 0.055) / 1.055), vec3(2.4)), step(0.04045, sc));
}

vec3 vfxLinearToSrgb(vec3 c) {
  vec3 lc = max(c, 0.0);
  return mix(lc * 12.92, 1.055 * pow(max(vec3(0.0001), lc), vec3(1.0 / 2.4)) - 0.055, step(0.0031308, lc));
}

float vfxLuminance(vec3 c) {
  return dot(c, vec3(0.2126, 0.7152, 0.0722));
}

vec3 vfxLinearSrgbToOklab(vec3 c) {
  vec3 lms = c * mat3(
    0.4122214708, 0.5363325363, 0.0514459929,
    0.2119034982, 0.6806995451, 0.1073969566,
    0.0883024619, 0.2817188376, 0.6299787005
  );
  lms = sign(lms) * pow(max(vec3(0.0001), abs(lms)), vec3(1.0 / 3.0));
  return lms * mat3(
    0.2104542553, 0.7936177850, -0.0040720468,
    1.9779984951, -2.4285922050, 0.4505937099,
    0.0259040371, 0.7827717662, -0.8086757660
  );
}

vec3 vfxOklabToLinearSrgb(vec3 lab) {
  vec3 lms = lab * mat3(
    1.0, 0.3963377774, 0.2158037573,
    1.0, -0.1055613458, -0.0638541728,
    1.0, -0.0894841775, -1.2914855480
  );
  lms = lms * lms * lms;
  return lms * mat3(
    4.0767416621, -3.3077115913, 0.2309699292,
    -1.2684380046, 2.6097574011, -0.3413193965,
    -0.0041960863, -0.7034186147, 1.7076147010
  );
}

vec3 vfxMixOklab(vec3 a, vec3 b, float t) {
  return vfxOklabToLinearSrgb(mix(vfxLinearSrgbToOklab(a), vfxLinearSrgbToOklab(b), t));
}

vec3 vfxCosinePalette(float t, vec3 a, vec3 b, vec3 c, vec3 d) {
  return a + b * cos(6.28318530717959 * (c * t + d));
}

vec3 vfxBlackbody(float kelvin) {
  float T = clamp(kelvin, 1000.0, 15000.0);
  float u = (0.860117757 + 1.54118254e-4 * T + 1.28641212e-7 * T * T) /
            (1.0 + 8.42420235e-4 * T + 7.08145163e-7 * T * T);
  float v = (0.317398726 + 4.22806245e-5 * T + 4.20481691e-8 * T * T) /
            (1.0 - 2.89741816e-5 * T + 1.61456053e-7 * T * T);
  float denom = max(2.0 * u - 8.0 * v + 4.0, 1e-4);
  float x = 3.0 * u / denom;
  float y = 2.0 * v / max(denom, 1e-4);
  vec3 xyz = vec3(x / max(y, 1e-4), 1.0, (1.0 - x - y) / max(y, 1e-4));
  vec3 rgb = xyz * mat3(
    3.2406, -1.5372, -0.4986,
    -0.9689, 1.8758, 0.0415,
    0.0557, -0.2040, 1.0570
  );
  rgb = max(rgb, 0.0);
  return rgb / max(max(rgb.r, rgb.g), max(rgb.b, 1e-6));
}
`;

export const VFX_PROCEDURAL_GLSL_SNIPPETS                         = {
  hash: VFX_HASH_GLSL,
  pcgHashGlsl3: VFX_PCG_HASH_GLSL3,
  noise: VFX_NOISE_GLSL,
  domainWarp: VFX_DOMAIN_WARP_GLSL,
  sdf2d: VFX_SDF2D_GLSL,
  colorRamp: VFX_COLOR_RAMP_GLSL,
};

/**
 * Composes deduplicated procedural GLSL helper chunks for custom ShaderMaterials.
 */
export function composeProceduralGlsl(parts                                = ['noise', 'domainWarp', 'sdf2d', 'colorRamp'])         {
  const ordered                       = [];
  const seen = new Set                    ();
  const add = (p                    ) => {
    if (seen.has(p)) return;
    if (p === 'noise') {
      seen.add('hash');
    }
    if (p === 'domainWarp' && !seen.has('noise')) {
      add('noise');
    }
    seen.add(p);
    ordered.push(p);
  };
  for (const p of parts) add(p);
  return ordered.map((p) => VFX_PROCEDURAL_GLSL_SNIPPETS[p]).join('\n');
}
// --- Source: assets/vfx-kit/ImpactPostPass.ts ---
/**
 * Unified Optical VFX Post-Processing Pass (place AFTER OutputPass).
 * Includes an early-out dormant fast-path when all effect intensities are 0.
 *
 * Capabilities:
 *  - Expanding radial optical shockwave refraction + chromatic fringe
 *  - Localized thermal heat-haze shimmer
 *  - Spherical lens refraction (shields / stasis bubbles)
 *  - Einstein-ring gravitational lensing + event horizon
 *  - 5 bespoke 1-3 frame anime/graphic impact modes (disable when reducedMotion=true):
 *      0 = Shattered Clockwork / Radial Dial
 *      1 = Diagonal Dimension-Cut Slash Inversion
 *      2 = Pitch-Black Solar Eclipse Corona
 *      3 = Shattered Voronoi Crystal Fracture
 *      4 = High-Voltage Inverted RGB Scan-Glitch
 */

export const ImpactPostShader = {
  uniforms: {
    tDiffuse: { value: null                         },
    uTime: { value: 0 },
    uAspect: { value: 16 / 9 },
    uTargetUV: { value: new THREE.Vector2(0.5, 0.5) },
    uImpactFrame: { value: 0 },
    uImpactMode: { value: 0 },
    uImpactAngle: { value: -0.45 },
    uColorWash: { value: 0 },
    uWashColorA: { value: new THREE.Color('#20e0c0') },
    uWashColorB: { value: new THREE.Color('#f6f8b0') },
    uChroma: { value: 0 },
    uFlash: { value: 0 },
    uShockwaveProgress: { value: 0 },
    uShockwaveStrength: { value: 0 },
    uHeatHaze: { value: 0 },
    uBubbleDistort: { value: 0 },
    uBubbleRadius: { value: 0.28 },
    uBlackHoleMass: { value: 0 },
    uBlackHoleRadius: { value: 0.14 },
  },
  vertexShader: /* glsl */ `
    varying vec2 vUv;
    void main() {
      vUv = uv;
      gl_Position = projectionMatrix * modelViewMatrix * vec4(position, 1.0);
    }
  `,
  fragmentShader: /* glsl */ `
    uniform sampler2D tDiffuse;
    uniform float uTime;
    uniform float uAspect;
    uniform vec2 uTargetUV;
    uniform float uImpactFrame;
    uniform float uImpactMode;
    uniform float uImpactAngle;
    uniform float uColorWash;
    uniform vec3 uWashColorA;
    uniform vec3 uWashColorB;
    uniform float uChroma;
    uniform float uFlash;
    uniform float uShockwaveProgress;
    uniform float uShockwaveStrength;
    uniform float uHeatHaze;
    uniform float uBubbleDistort;
    uniform float uBubbleRadius;
    uniform float uBlackHoleMass;
    uniform float uBlackHoleRadius;
    varying vec2 vUv;

    float sq(float x) {
      return x * x;
    }

    float hash11(float p) {
      p = fract(p * 0.1031);
      p *= p + 33.33;
      p *= p + p;
      return fract(p);
    }

    vec2 hash22(vec2 p) {
      vec3 p3 = fract(vec3(p.xyx) * vec3(0.1031, 0.1030, 0.0973));
      p3 += dot(p3, p3.yzx + 33.33);
      return fract((p3.xx + p3.yz) * p3.zy);
    }

    float angularNoise(float ang, float freq, float seed) {
      float x = (ang / 6.2831853 + 0.5) * freq;
      float i = floor(x);
      float f = fract(x);
      float u = f * f * (3.0 - 2.0 * f);
      float a = hash11(mod(i, freq) + seed * 37.0);
      float b = hash11(mod(i + 1.0, freq) + seed * 37.0);
      return mix(a, b, u);
    }

    float voronoiCrack(vec2 x) {
      vec2 n = floor(x);
      vec2 f = fract(x);
      float md = 8.0;
      vec2 mr = vec2(0.0);
      for (int j = -1; j <= 1; j++) {
        for (int i = -1; i <= 1; i++) {
          vec2 g = vec2(float(i), float(j));
          vec2 r = g + hash22(n + g) - f;
          float d = dot(r, r);
          if (d < md) {
            md = d;
            mr = r;
          }
        }
      }
      md = 8.0;
      for (int j = -1; j <= 1; j++) {
        for (int i = -1; i <= 1; i++) {
          vec2 g = vec2(float(i), float(j));
          vec2 r = g + hash22(n + g) - f;
          if (dot(mr - r, mr - r) > 0.0001) {
            md = min(md, dot(0.5 * (mr + r), normalize(r - mr + vec2(1e-5, 0.0))));
          }
        }
      }
      return md;
    }

    float speedLines(float ang, float r, float seed) {
      float l1 = angularNoise(ang, 160.0, 2.0 + seed);
      float l2 = angularNoise(ang, 320.0, 8.0 + seed);
      float base = clamp(l1 * 0.5 + l2 * 0.65, 0.0, 1.0);
      return pow(max(0.0001, base), 3.0) * smoothstep(0.12, 0.36, r);
    }

    void main() {
      // Dormant fast-path: single texture fetch when no optical VFX are active
      float activeSum = uImpactFrame + uColorWash + uChroma + uFlash +
                        uShockwaveStrength + uHeatHaze + uBubbleDistort + uBlackHoleMass;
      if (activeSum <= 0.001) {
        gl_FragColor = texture2D(tDiffuse, vUv);
        return;
      }

      vec2 uv = vUv;
      vec2 toTarget = uv - uTargetUV;
      vec2 toAspect = vec2(toTarget.x * uAspect, toTarget.y);
      float r = length(toAspect);
      float ang = atan(toAspect.y, toAspect.x);
      vec2 radDir = (r > 1e-4) ? (toTarget / max(length(toTarget), 1e-4)) : vec2(0.0);

      // 1. Expanding radial optical shockwave refraction
      float shockCa = 0.0;
      if (uShockwaveStrength > 0.001 && uShockwaveProgress > 0.001 && uShockwaveProgress < 0.999) {
        float waveR = uShockwaveProgress * 1.15;
        float distWave = r - waveR;
        float bandArg = distWave / 0.065;
        float waveBand = exp(-(bandArg * bandArg));
        float fadeWave = (1.0 - uShockwaveProgress) * uShockwaveStrength;
        uv += radDir * sin(distWave * 42.0) * waveBand * 0.024 * fadeWave;
        shockCa = waveBand * fadeWave * 0.014;
      }

      // 2. Localized thermal heat-haze shimmer
      if (uHeatHaze > 0.001) {
        float heatMask = exp(-r * r * 5.2) * uHeatHaze;
        float hX = sin(uv.y * 58.0 - uTime * 14.0 + uv.x * 16.0);
        float hY = cos(uv.x * 46.0 - uTime * 11.5);
        uv += vec2(hX, hY) * 0.0038 * heatMask;
      }

      // 3. Spherical lens refraction (shields / stasis bubbles)
      if (uBubbleDistort > 0.001 && r < uBubbleRadius * 1.08) {
        float normR = clamp(r / max(uBubbleRadius, 0.001), 0.0, 1.0);
        float lens = sin(normR * 3.14159265);
        uv -= toTarget * (lens * lens * 0.048 * uBubbleDistort * (1.0 + 0.45 * normR));
      }

      // 4. Einstein-ring gravitational lensing
      float bhPhoton = 0.0;
      float bhCoreMask = 0.0;
      if (uBlackHoleMass > 0.001) {
        float rs = max(uBlackHoleRadius, 0.02);
        float outside = smoothstep(rs * 0.72, rs * 1.08, r);
        float bend = (rs * rs * 1.65 * uBlackHoleMass) / max(r * r + rs * 0.25, 0.004);
        uv -= radDir * min(bend, 0.22) * outside;
        float ringArg = (r - rs * 1.06) / max(rs * 0.16, 0.005);
        bhPhoton = exp(-(ringArg * ringArg)) * uBlackHoleMass;
        bhCoreMask = (1.0 - smoothstep(rs * 0.68, rs * 0.96, r)) * uBlackHoleMass;
      }

      // Sample scene with optional radial chromatic aberration
      float totalCa = uChroma + shockCa;
      vec3 col;
      if (totalCa > 0.0005) {
        vec2 caOff = radDir * totalCa;
        col.r = texture2D(tDiffuse, clamp(uv + caOff, 0.001, 0.999)).r;
        col.g = texture2D(tDiffuse, clamp(uv, 0.001, 0.999)).g;
        col.b = texture2D(tDiffuse, clamp(uv - caOff, 0.001, 0.999)).b;
      } else {
        col = texture2D(tDiffuse, clamp(uv, 0.001, 0.999)).rgb;
      }

      if (bhCoreMask > 0.001) col *= (1.0 - clamp(bhCoreMask, 0.0, 1.0));
      if (bhPhoton > 0.001) col += mix(uWashColorA, uWashColorB, 0.5) * bhPhoton * 1.65;

      // 5. Color wash & brief radial flash
      if (uColorWash > 0.001) {
        vec3 wash = mix(uWashColorA, uWashColorB, smoothstep(0.1, 0.9, vUv.x + vUv.y * 0.35));
        col = mix(col, col * wash * 1.35 + wash * 0.14, clamp(uColorWash, 0.0, 0.85));
      }
      if (uFlash > 0.001) {
        float radialFlash = exp(-r * r * 2.2) * uFlash;
        col += mix(uWashColorB, vec3(1.0), 0.6) * radialFlash * 0.85;
      }

      // 6. Bespoke 1-3 frame anime/graphic impact frames
      if (uImpactFrame > 0.001) {
        float lum = dot(col, vec3(0.299, 0.587, 0.114));
        float lines = speedLines(ang, r, floor(uImpactMode + 0.5));
        vec3 impactCol = col;

        if (uImpactMode < 0.5) {
          // Mode 0: Shattered clockwork dial inversion
          float dial = exp(-sq((r - 0.34) * 42.0)) + exp(-sq((r - 0.44) * 34.0));
          float ticks = smoothstep(0.94, 0.99, cos(ang * 12.0)) * smoothstep(0.32, 0.36, r) * (1.0 - smoothstep(0.42, 0.46, r));
          float ink = step(0.38, 1.0 - lum);
          impactCol = mix(vec3(0.03, 0.04, 0.06), uWashColorB, ink) + uWashColorA * (dial + ticks + lines * 0.9);
        } else if (uImpactMode < 1.5) {
          // Mode 1: Diagonal dimension-cut slash inversion
          float ca = cos(uImpactAngle), sa = sin(uImpactAngle);
          vec2 rot = vec2(toAspect.x * ca - toAspect.y * sa, toAspect.x * sa + toAspect.y * ca);
          float cut = exp(-abs(rot.y) * 55.0);
          float sideInvert = step(0.0, rot.y);
          vec3 hi = mix(vec3(0.04, 0.01, 0.02), uWashColorA, step(0.32, lum));
          impactCol = mix(hi, 1.0 - hi, sideInvert * 0.78) + vec3(1.0) * cut * 1.8 + uWashColorB * lines * 0.8;
        } else if (uImpactMode < 2.5) {
          // Mode 2: Pitch-black solar eclipse corona
          float sun = 1.0 - smoothstep(0.18, 0.21, r);
          float corona = exp(-sq((r - 0.22) * 18.0)) * (1.2 + lines * 2.2);
          impactCol = mix(vec3(0.02, 0.015, 0.03), uWashColorA * 1.4, corona + lines * 0.7) * (1.0 - sun);
        } else if (uImpactMode < 3.5) {
          // Mode 3: Shattered Voronoi crystal fracture
          float crack = 1.0 - smoothstep(0.01, 0.06, voronoiCrack(toAspect * 6.5));
          impactCol = mix(vec3(0.03, 0.07, 0.14), uWashColorA, step(0.42, lum)) +
                      mix(uWashColorB, vec3(1.0), 0.7) * (crack * 1.5 + lines * 0.65);
        } else {
          // Mode 4: High-voltage RGB scan-glitch inversion
          float scan = step(0.5, fract(vUv.y * 90.0 + uTime * 20.0));
          vec3 inv = vec3(1.0) - col;
          impactCol = mix(inv * uWashColorA * 1.5, vec3(0.02, 0.03, 0.08), scan * 0.55) +
                      uWashColorB * lines * 1.15;
        }

        col = mix(col, impactCol, clamp(uImpactFrame, 0.0, 1.0));
      }

      gl_FragColor = vec4(col, 1.0);
    }
  `,
};

export function createImpactPostMaterial(aspect = 16 / 9)                       {
  const uniforms = THREE.UniformsUtils.clone(ImpactPostShader.uniforms);
  uniforms.uAspect.value = aspect;
  return new THREE.ShaderMaterial({
    uniforms,
    vertexShader: ImpactPostShader.vertexShader,
    fragmentShader: ImpactPostShader.fragmentShader,
  });
}

export function createImpactPostPass(
  aspect = 16 / 9,
  ShaderPassCtor                                                                  = null,
  inputUniform = "tDiffuse",
)      {
  const mat = createImpactPostMaterial(aspect);
  if (ShaderPassCtor) {
    return new ShaderPassCtor(mat, inputUniform);
  }
  return {
    fullscreenMaterial: mat,
    get uniforms() {
      return mat.uniforms;
    },
    dispose() {
      mat.dispose();
    },
  };
}

export function resetImpactPostUniforms(pass            )       {
  const u = pass.uniforms;
  u.uImpactFrame.value = 0;
  u.uColorWash.value = 0;
  u.uChroma.value = 0;
  u.uFlash.value = 0;
  u.uShockwaveProgress.value = 0;
  u.uShockwaveStrength.value = 0;
  u.uHeatHaze.value = 0;
  u.uBubbleDistort.value = 0;
  u.uBlackHoleMass.value = 0;
}

const _projTmp = new THREE.Vector3();

/**
 * Projects a world-space VFX anchor into screen UV space for optical shockwaves/lensing.
 * Returns false if the anchor is behind the camera so callers can suppress offscreen warps.
 */
export function setImpactTargetWorldPos(
  pass            ,
  worldPos               ,
  camera              ,
)          {
  _projTmp.copy(worldPos).project(camera);
  if (_projTmp.z > 1.0) return false;
  (pass.uniforms.uTargetUV.value                 ).set(
    _projTmp.x * 0.5 + 0.5,
    _projTmp.y * 0.5 + 0.5,
  );
  return true;
}
