import * as T from "three";
import {
  RenderMode,
  SphereEmitter,
  ConeEmitter,
  ConstantValue,
  IntervalValue,
  ConstantColor,
  Gradient,
  ColorOverLife,
  SizeOverLife,
  FrameOverLife,
  ApplyForce,
  PiecewiseBezier,
  Bezier,
  Vector3 as QVec3,
  Vector4 as QVec4,
} from "three.quarks";
import {
  clamp01,
  smoothstep,
  easeOutExpo,
  createPolarRingGeometry,
  createArcRibbonGeometry,
  createMuzzleRingGeometry,
  createEnergyDomeGeometry,
  createGroundVortexMaterial,
  createEnergyRibbonMaterial,
  createEnergyDomeMaterial,
  createSdfSigilMaterial,
  collectCrossedCues,
} from "maxa-vfx/kit";

export const DEFAULT_SOCKETS = {
  weapon: "hand_r_weapon",
  weapon_l: "hand_l_weapon",
  blade_base: "blade_base",
  blade_tip: "blade_tip",
  hand_r: "hand_r",
  hand_l: "hand_l",
  foot_l: "foot_l",
  foot_r: "foot_r",
  chest: "spine_03",
};

export const VFX_PALETTES = {
  arcane: {
    primary: "#25ecf5",
    secondary: "#0a6b8a",
    core: "#fff8df",
    glow: "#f1d9a4",
    smoke: "#1d3b4d",
  },
  fire: {
    primary: "#ff6a1a",
    secondary: "#9e1c0e",
    core: "#fff2c6",
    glow: "#ffb838",
    smoke: "#2d1916",
  },
  ice: {
    primary: "#5ae4ff",
    secondary: "#1a5b94",
    core: "#f2fdff",
    glow: "#a8f7ff",
    smoke: "#1f344a",
  },
  lightning: {
    primary: "#7ee8ff",
    secondary: "#3b4fe8",
    core: "#ffffff",
    glow: "#d8b4ff",
    smoke: "#21264a",
  },
  shadow: {
    primary: "#9f4dff",
    secondary: "#2b124c",
    core: "#f0dcff",
    glow: "#d18bff",
    smoke: "#120c1a",
  },
  holy: {
    primary: "#ffd447",
    secondary: "#b87414",
    core: "#fffef0",
    glow: "#fff09c",
    smoke: "#3a3120",
  },
};

const DEFAULT_TEXTURES = {
  glow: "soft_glow.png",
  streak: "slash_streak.png",
  spark: "spark_flare.png",
  smoke: "smoke_billow.png",
  flipbook: "splash_flipbook_4x4.png",
};

const RESERVED_LEGACY_KEYS = new Set([
  "schema",
  "fps",
  "armature",
  "socket",
  "sockets",
  "root",
  "tipNode",
  "baseNode",
  "tipOffset",
  "baseOffset",
  "clips",
  "style_palette",
  "palette",
  "textures",
  "bindings",
  "presetSpec",
  "presets",
  "events",
]);

function normalizeHex(value, fallback) {
  if (typeof value !== "string") return fallback;
  const s = value.trim();
  if (/^#[0-9a-fA-F]{6}$/.test(s)) return s.toLowerCase();
  if (/^#[0-9a-fA-F]{3}$/.test(s)) {
    return `#${s[1]}${s[1]}${s[2]}${s[2]}${s[3]}${s[3]}`.toLowerCase();
  }
  return fallback;
}

export function resolveStylePalette(stylePalette = "arcane", overrides = null) {
  let presetName = "arcane";
  let rawObj = {};
  if (typeof stylePalette === "string") {
    presetName = stylePalette.trim().toLowerCase();
  } else if (stylePalette && typeof stylePalette === "object") {
    rawObj = stylePalette;
    if (typeof stylePalette.preset === "string") {
      presetName = stylePalette.preset.trim().toLowerCase();
    } else if (typeof stylePalette.theme === "string") {
      presetName = stylePalette.theme.trim().toLowerCase();
    } else if (typeof stylePalette.name === "string") {
      presetName = stylePalette.name.trim().toLowerCase();
    }
  }
  const base = VFX_PALETTES[presetName] || VFX_PALETTES.arcane;
  const merged = { ...rawObj, ...(overrides && typeof overrides === "object" ? overrides : {}) };
  return {
    preset: VFX_PALETTES[presetName] ? presetName : "custom",
    primary: normalizeHex(merged.primary, base.primary),
    secondary: normalizeHex(merged.secondary, base.secondary),
    core: normalizeHex(merged.core, base.core),
    glow: normalizeHex(merged.glow ?? merged.accent, base.glow),
    smoke: normalizeHex(merged.smoke ?? merged.dark, base.smoke),
  };
}

function normalizeCueType(rawType, rawName = "") {
  const s = String(rawType || rawName || "").trim().toLowerCase();
  if (!s) return "hit";
  if (s === "charge" || s.startsWith("charge_") || s === "windup" || s === "anticipation") {
    return s === "charge_end" ? "charge_end" : "charge";
  }
  if (s === "hold_end" || s === "chargeend" || s === "holdend") return "charge_end";
  if (s === "swing" || s.startsWith("swing_") || s === "slash" || s.startsWith("slash_") || s === "cast" || s === "cast_start" || s === "release") {
    return s === "swing_end" ? "swing_end" : "swing";
  }
  if (
    s === "hit" ||
    (s.startsWith("hit_") && s !== "hit_stop") ||
    s === "impact" ||
    s.startsWith("impact_") ||
    s === "climax" ||
    s === "strike" ||
    s === "slam" ||
    s === "detonate" ||
    s === "payload"
  ) {
    return "hit";
  }
  if (s === "recovery" || s.startsWith("recovery") || s === "recover" || s === "recovered") {
    return "recovery";
  }
  if (s === "dash" || s.startsWith("dash_") || s === "dodge" || s === "evade" || s === "roll" || s === "from" || s === "to") {
    if (s === "dash_end" || s === "to") return "dash_end";
    return "dash";
  }
  if (s === "footstep" || s.startsWith("footstep") || s.startsWith("step_") || s === "land") return "footstep";
  return s;
}

function readEventTimeSec(val, fps) {
  if (typeof val === "number" && Number.isFinite(val)) return val;
  if (val && typeof val === "object") {
    if (typeof val.time_sec === "number" && Number.isFinite(val.time_sec)) return val.time_sec;
    if (typeof val.time === "number" && Number.isFinite(val.time)) return val.time;
    if (typeof val.frame === "number" && Number.isFinite(val.frame)) return val.frame / fps;
  }
  return null;
}

function defaultSocketForCue(type, name, sockets) {
  const ln = String(name || "").toLowerCase();
  if (type === "footstep") {
    if (ln.endsWith("_l") || ln.includes("left")) return "foot_l";
    if (ln.endsWith("_r") || ln.includes("right")) return "foot_r";
    return "foot_l";
  }
  if (ln.endsWith("_l") || ln.includes("left")) return sockets.weapon_l ? "weapon_l" : "hand_l";
  if (type === "dash" || type === "recovery") return "root";
  return "weapon";
}

export function resolveSocketNodeName(socketRef, sockets = DEFAULT_SOCKETS, rootName = "root") {
  if (!socketRef) return sockets.weapon || DEFAULT_SOCKETS.weapon;
  if (socketRef === "root") return rootName || "root";
  if (sockets && Object.prototype.hasOwnProperty.call(sockets, socketRef)) {
    const mapped = sockets[socketRef];
    if (typeof mapped === "string" && mapped.trim()) return mapped;
    return DEFAULT_SOCKETS[socketRef] || socketRef;
  }
  return String(socketRef);
}

function synthesizeCuesFromEvents(evMap, fps, sockets) {
  const cues = [];
  for (const [key, val] of Object.entries(evMap || {})) {
    const t = readEventTimeSec(val, fps);
    if (t == null) continue;
    const normType = normalizeCueType(key, key);
    // Boundary-only markers (charge_end, swing_end, dash_end) still inform windows without double-spawning primary bursts
    const frame = val && typeof val === "object" && val.frame != null ? val.frame : Math.round(t * fps);
    const socket = (val && typeof val === "object" && val.socket) || defaultSocketForCue(normType, key, sockets);
    cues.push({
      type: normType,
      name: key,
      frame,
      time_sec: t,
      socket,
      ...(val && typeof val === "object" && val.hit_stop_ms != null ? { hit_stop_ms: Number(val.hit_stop_ms) } : {}),
      ...(val && typeof val === "object" && val.shake_trauma != null ? { shake_trauma: Number(val.shake_trauma) } : {}),
      ...(val && typeof val === "object" && Array.isArray(val.groundFxLocal) ? { groundFxLocal: val.groundFxLocal } : {}),
    });
  }
  cues.sort((a, b) => a.time_sec - b.time_sec);
  return cues;
}

function deriveClipWindows(cues, eventsMap, durationSec, groundFxDefault, fps = 30) {
  const evTime = (names) => {
    for (const n of names) {
      if (eventsMap[n] != null) {
        const t = readEventTimeSec(eventsMap[n], fps);
        if (t != null) return t;
      }
    }
    return null;
  };

  const chargeCues = cues.filter((c) => c.type === "charge");
  const swingCues = cues.filter((c) => c.type === "swing");
  const hitCues = cues.filter((c) => c.type === "hit");
  const dashCues = cues.filter((c) => c.type === "dash");
  const footCues = cues.filter((c) => c.type === "footstep");
  const recoveryCues = cues.filter((c) => c.type === "recovery");

  const chargeEndEv = evTime(["charge_end", "chargeEnd", "hold_end", "holdEnd"]);
  const swingEndEv = evTime(["swing_end", "swingEnd"]);
  const recoveryEndEv = evTime(["recovery_end", "recovered", "recover"]);
  const dashEndEv = evTime(["dash_end", "to"]);

  const chargeWindows = chargeCues.map((c, idx) => {
    const nextSwing = swingCues.find((s) => s.time_sec >= c.time_sec);
    const nextHit = hitCues.find((h) => h.time_sec >= c.time_sec);
    const nextCharge = chargeCues[idx + 1];
    let end = c.end_sec ?? (idx === 0 ? chargeEndEv : null) ?? nextSwing?.time_sec ?? nextHit?.time_sec ?? (c.time_sec + 0.65);
    if (nextCharge && end > nextCharge.time_sec) end = nextCharge.time_sec;
    end = Math.max(c.time_sec + 0.05, end);
    return {
      cue: c,
      start: c.time_sec,
      end,
      fadeEnd: end + 0.14,
      sigilEnd: (evTime(["hold_end", "holdEnd"]) ?? nextHit?.time_sec ?? end) + 0.18,
    };
  });

  const swingWindows = swingCues.map((c, idx) => {
    const nextHit = hitCues.find((h) => h.time_sec >= c.time_sec);
    const nextSwing = swingCues[idx + 1];
    const peak = nextHit ? nextHit.time_sec : c.time_sec + 0.22;
    let end = c.end_sec ?? (idx === 0 ? swingEndEv : null) ?? (nextHit ? nextHit.time_sec + 0.22 : (recoveryEndEv ?? c.time_sec + 0.36));
    if (nextSwing && end > nextSwing.time_sec) end = nextSwing.time_sec;
    end = Math.max(c.time_sec + 0.08, end);
    return {
      cue: c,
      start: c.time_sec,
      peak: Math.min(peak, end),
      end,
    };
  });

  const hitEvents = hitCues.map((c, idx) => {
    const nextHit = hitCues[idx + 1];
    const nextRecovery = recoveryCues.find((r) => r.time_sec > c.time_sec);
    let end = c.end_sec ?? (nextRecovery ? Math.min(nextRecovery.time_sec, c.time_sec + 0.72) : (recoveryEndEv && idx === hitCues.length - 1 ? Math.min(recoveryEndEv, c.time_sec + 0.72) : c.time_sec + 0.55));
    if (nextHit && end > nextHit.time_sec) end = Math.max(c.time_sec + 0.08, nextHit.time_sec - 0.01);
    return {
      cue: c,
      start: c.time_sec,
      end: Math.max(c.time_sec + 0.12, end),
      hit_stop_ms: c.hit_stop_ms ?? 55,
      shake_trauma: c.shake_trauma ?? 0.35,
      groundFxLocal: c.groundFxLocal || groundFxDefault || null,
    };
  });

  const dashWindows = dashCues.map((c, idx) => {
    const nextDash = dashCues[idx + 1];
    let end = c.end_sec ?? (idx === 0 ? dashEndEv : null) ?? Math.min(durationSec || c.time_sec + 0.55, c.time_sec + 0.48);
    if (nextDash && end > nextDash.time_sec) end = nextDash.time_sec;
    return {
      cue: c,
      start: c.time_sec,
      end: Math.max(c.time_sec + 0.1, end) + 0.12,
    };
  });

  const footstepEvents = footCues.map((c) => ({
    cue: c,
    start: c.time_sec,
    end: c.end_sec ?? c.time_sec + 0.28,
  }));

  return {
    chargeWindows,
    swingWindows,
    hitEvents,
    dashWindows,
    footstepEvents,
  };
}

const LEGACY_TO_SNAKE = {
  chargeStart: "charge_start",
  chargeEnd: "charge_end",
  holdEnd: "hold_end",
  swingStart: "swing_start",
  swing: "swing_start",
  impact: "hit",
  recover: "recovery_end",
  recovered: "recovery_end",
  from: "dash_start",
  to: "dash_end",
};

function adaptLegacyClip(clipName, rawObj, fps, sockets) {
  const evOut = {};
  let groundFxLocal = null;
  for (const [k, v] of Object.entries(rawObj || {})) {
    if (k === "groundFxLocal" && Array.isArray(v)) {
      groundFxLocal = v;
      continue;
    }
    if (typeof v !== "number" || !Number.isFinite(v)) continue;
    const snake = LEGACY_TO_SNAKE[k] || k;
    evOut[snake] = { frame: Math.round(v * fps), time_sec: v };
  }
  const times = Object.values(evOut).map((e) => e.time_sec);
  const durationSec = times.length ? Math.max(...times) + 0.25 : 1.0;
  const cues = synthesizeCuesFromEvents(evOut, fps, sockets);
  return {
    name: clipName,
    fps,
    frame_start: 0,
    frame_end: Math.round(durationSec * fps),
    duration_sec: durationSec,
    loop: clipName === "idle" || clipName === "walk" || clipName === "run",
    events: evOut,
    cues,
    groundFxLocal,
    windows: deriveClipWindows(cues, evOut, durationSec, groundFxLocal, fps),
  };
}

/**
 * Normalizes `maxa.vfx-events/v1` (with arbitrary clip names, `cues[]`, `events.<snake_case>`,
 * and `sockets`) OR legacy flat specs (`{ socket, attack_special, attack_normal, dash }`)
 * into a single canonical structure.
 */
export function adaptVfxEvents(rawEvents = {}) {
  const raw = rawEvents && typeof rawEvents === "object" ? rawEvents : {};
  const topFps = Number(raw.fps || 30);
  const root = typeof raw.root === "string" && raw.root.trim() ? raw.root.trim() : "root";

  const sockets = { ...DEFAULT_SOCKETS };
  if (typeof raw.socket === "string" && raw.socket.trim()) {
    sockets.weapon = raw.socket.trim();
  }
  if (typeof raw.tipNode === "string" && raw.tipNode.trim()) {
    sockets.blade_tip = raw.tipNode.trim();
  }
  if (typeof raw.baseNode === "string" && raw.baseNode.trim()) {
    sockets.blade_base = raw.baseNode.trim();
  }
  if (raw.sockets && typeof raw.sockets === "object") {
    for (const [k, v] of Object.entries(raw.sockets)) {
      if (v === null) {
        sockets[k] = null;
      } else if (typeof v === "string" && v.trim()) {
        sockets[k] = v.trim();
      }
    }
  }

  const clips = {};
  const isV1 = raw.schema === "maxa.vfx-events/v1" || (raw.clips && typeof raw.clips === "object");

  if (isV1 && raw.clips && typeof raw.clips === "object") {
    for (const [clipKey, clipVal] of Object.entries(raw.clips)) {
      if (!clipVal || typeof clipVal !== "object") continue;
      const clipName = String(clipVal.name || clipKey);
      const fps = Number(clipVal.fps || topFps || 30);
      const evMap = {};
      for (const [ek, ev] of Object.entries(clipVal.events || {})) {
        const t = readEventTimeSec(ev, fps);
        if (t == null) continue;
        const fr = ev && typeof ev === "object" && ev.frame != null ? ev.frame : Math.round(t * fps);
        evMap[ek] = { frame: fr, time_sec: t };
      }

      let cues;
      if (Array.isArray(clipVal.cues) && clipVal.cues.length > 0) {
        cues = clipVal.cues
          .map((c) => {
            if (!c || typeof c !== "object") return null;
            const t = readEventTimeSec(c, fps) ?? 0;
            const type = normalizeCueType(c.type || c.name, c.name);
            const name = String(c.name || c.type || type);
            return {
              type,
              name,
              frame: c.frame ?? Math.round(t * fps),
              time_sec: t,
              ...(c.end_sec != null ? { end_sec: Number(c.end_sec) } : {}),
              socket: c.socket || defaultSocketForCue(type, name, sockets),
              ...(c.hit_stop_ms != null ? { hit_stop_ms: Number(c.hit_stop_ms) } : {}),
              ...(c.shake_trauma != null ? { shake_trauma: Number(c.shake_trauma) } : {}),
              ...(Array.isArray(c.groundFxLocal) ? { groundFxLocal: c.groundFxLocal } : {}),
            };
          })
          .filter(Boolean)
          .sort((a, b) => a.time_sec - b.time_sec);
      } else {
        cues = synthesizeCuesFromEvents(evMap, fps, sockets);
      }

      const maxTime = cues.length ? Math.max(...cues.map((c) => c.end_sec ?? c.time_sec)) : 0;
      const frameEnd = Number(clipVal.frame_end ?? Math.round((clipVal.duration_sec ?? maxTime) * fps));
      const frameStart = Number(clipVal.frame_start ?? 0);
      const durationSec = Number(
        clipVal.duration_sec ?? (frameEnd > frameStart ? (frameEnd - frameStart) / fps : maxTime + 0.25)
      );
      const groundFxLocal = Array.isArray(clipVal.groundFxLocal) ? clipVal.groundFxLocal : null;

      clips[clipName] = {
        name: clipName,
        fps,
        frame_start: frameStart,
        frame_end: frameEnd,
        duration_sec: durationSec,
        loop: Boolean(clipVal.loop),
        events: evMap,
        cues,
        groundFxLocal,
        windows: deriveClipWindows(cues, evMap, durationSec, groundFxLocal, fps),
      };
    }
  } else {
    // Graceful fallback for legacy flat specs ({ socket, attack_special, attack_normal, dash, ... })
    for (const [key, val] of Object.entries(raw)) {
      if (RESERVED_LEGACY_KEYS.has(key) || !val || typeof val !== "object" || Array.isArray(val)) continue;
      clips[key] = adaptLegacyClip(key, val, topFps, sockets);
    }
  }

  return {
    schema: "maxa.vfx-events/v1",
    fps: topFps,
    root,
    sockets,
    tipOffset: Array.isArray(raw.tipOffset) ? raw.tipOffset : [0, 0.82, 0.14],
    baseOffset: Array.isArray(raw.baseOffset) ? raw.baseOffset : [0, 0.16, 0.02],
    clips,
    isLegacy: !isV1,
  };
}

export function matchClipPattern(pattern, value) {
  if (!pattern || pattern === "*") return true;
  const p = String(pattern);
  if (!p.includes("*")) return p === value;
  const escaped = p.replace(/[.+?^${}()|[\]\\]/g, "\\$&").replace(/\*/g, ".*");
  return new RegExp(`^${escaped}$`).test(String(value || ""));
}

/**
 * Resolves declarative `vfx-preset-spec/v1` (`style_palette`, `textures`, `bindings[]`).
 */
export function resolveVfxPresetSpec(rawPresetSpec = null, adaptedEvents = null) {
  const raw = rawPresetSpec && typeof rawPresetSpec === "object" ? rawPresetSpec : {};
  const palette = resolveStylePalette(raw.style_palette ?? raw.palette ?? "arcane");

  const rawTex = raw.textures && typeof raw.textures === "object" ? raw.textures : {};
  const textures = {
    glow: rawTex.glow || rawTex.soft_glow || DEFAULT_TEXTURES.glow,
    streak: rawTex.streak || rawTex.slash_streak || DEFAULT_TEXTURES.streak,
    spark: rawTex.spark || rawTex.spark_flare || DEFAULT_TEXTURES.spark,
    smoke: rawTex.smoke || rawTex.smoke_billow || DEFAULT_TEXTURES.smoke,
    flipbook: rawTex.flipbook || rawTex.splash_flipbook_4x4 || DEFAULT_TEXTURES.flipbook,
  };

  const rawBindings = Array.isArray(raw.bindings) ? raw.bindings : [];
  const bindings = rawBindings
    .filter((b) => b && typeof b === "object")
    .map((b) => {
      const clip = String(b.clip || "*");
      const cueType = normalizeCueType(b.cue_type ?? b.cueType ?? b.cue ?? "*", "*");
      const cueName = b.cue_name != null ? String(b.cue_name) : (b.cueName != null ? String(b.cueName) : "*");
      return {
        clip,
        cue_type: cueType === "" ? "*" : cueType,
        cue_name: cueName === "" ? "*" : cueName,
        preset: String(b.preset || ""),
        socket: b.socket != null ? String(b.socket) : null,
        scale: b.scale != null && Number.isFinite(Number(b.scale)) ? Number(b.scale) : 1.0,
        intensity: b.intensity != null && Number.isFinite(Number(b.intensity)) ? Number(b.intensity) : 1.0,
        ...(b.hit_stop_ms != null ? { hit_stop_ms: Number(b.hit_stop_ms) } : {}),
        ...(b.shake_trauma != null ? { shake_trauma: Number(b.shake_trauma) } : {}),
        enabled: b.enabled !== false && b.preset !== "none",
      };
    });

  return {
    schema: "maxa.vfx-preset-spec/v1",
    palette,
    textures,
    bindings,
    exclusiveBindings: Boolean(raw.exclusiveBindings),
    sockets: adaptedEvents?.sockets || { ...DEFAULT_SOCKETS },
  };
}

function defaultPresetsForCueType(cueType) {
  if (cueType === "charge") return ["weapon_charge", "ground_sigil"];
  if (cueType === "swing") return ["blade_ribbon"];
  if (cueType === "hit") return ["impact_burst", "hitstop_shake"];
  if (cueType === "dash") return ["dash_slipstream"];
  if (cueType === "footstep") return ["footstep_dust"];
  return [];
}

/**
 * Resolves which presets/sockets/scales/intensities should fire for `(clipName, cue)`.
 */
export function resolveCueBindings(resolvedSpec, adaptedEvents, clipName, cue) {
  const sockets = adaptedEvents?.sockets || resolvedSpec?.sockets || DEFAULT_SOCKETS;
  const rootName = adaptedEvents?.root || "root";
  const cueType = cue?.type || "hit";
  const cueName = cue?.name || cueType;

  const matched = [];
  for (const b of resolvedSpec?.bindings || []) {
    if (!matchClipPattern(b.clip, clipName)) continue;
    if (b.cue_type !== "*" && b.cue_type !== cueType) continue;
    if (b.cue_name !== "*" && !matchClipPattern(b.cue_name, cueName)) continue;
    const score =
      (b.clip !== "*" && !b.clip.includes("*") ? 4 : b.clip !== "*" ? 2 : 0) +
      (b.cue_name !== "*" ? 2 : 0) +
      (b.cue_type !== "*" ? 1 : 0);
    matched.push({ binding: b, score });
  }

  if (matched.length > 0) {
    matched.sort((a, b) => b.score - a.score);
    const byPreset = new Map();
    for (const { binding } of matched) {
      if (!binding.enabled) {
        if (binding.preset && binding.preset !== "none") byPreset.set(binding.preset, null);
        continue;
      }
      const presetKey = binding.preset || defaultPresetsForCueType(cueType)[0];
      if (!presetKey || presetKey === "none") continue;
      if (!byPreset.has(presetKey)) {
        const sockRef = binding.socket ?? cue?.socket ?? (presetKey === "ground_sigil" || presetKey === "dash_slipstream" ? "root" : "weapon");
        byPreset.set(presetKey, {
          preset: presetKey,
          socketRef: sockRef,
          socketNode: resolveSocketNodeName(sockRef, sockets, rootName),
          scale: binding.scale ?? 1.0,
          intensity: binding.intensity ?? 1.0,
          hit_stop_ms: binding.hit_stop_ms ?? cue?.hit_stop_ms,
          shake_trauma: binding.shake_trauma ?? cue?.shake_trauma,
        });
      }
    }
    return [...byPreset.values()].filter(Boolean);
  }

  if (resolvedSpec?.exclusiveBindings) return [];

  return defaultPresetsForCueType(cueType).map((presetKey) => {
    const sockRef = presetKey === "ground_sigil" || presetKey === "dash_slipstream"
      ? "root"
      : (cue?.socket || defaultSocketForCue(cueType, cueName, sockets));
    return {
      preset: presetKey,
      socketRef: sockRef,
      socketNode: resolveSocketNodeName(sockRef, sockets, rootName),
      scale: 1.0,
      intensity: 1.0,
      hit_stop_ms: cue?.hit_stop_ms,
      shake_trauma: cue?.shake_trauma,
    };
  });
}

/**
 * Pure deterministic VFX state evaluation at `(clipName, clipTime)`.
 */
export function evaluateClipVfxState(adaptedEvents, resolvedSpec, clipName, clipTime) {
  const clip = adaptedEvents?.clips?.[clipName] || null;
  if (!clip) {
    return { active: false, clip: null, presets: {} };
  }

  const t = Number(clipTime) || 0;
  const w = clip.windows;
  const activePresets = {};

  const recordPreset = (binding, info) => {
    const cur = activePresets[binding.preset];
    if (!cur || info.strength >= cur.strength) {
      activePresets[binding.preset] = {
        ...binding,
        ...info,
      };
    }
  };

  for (const ch of w.chargeWindows) {
    if (t >= ch.start && t <= ch.fadeEnd) {
      const u = clamp01((t - ch.start) / Math.max(ch.end - ch.start, 0.01));
      const fade = t <= ch.end ? smoothstep(ch.start, ch.start + 0.12, t) : 1 - smoothstep(ch.end, ch.fadeEnd, t);
      for (const b of resolveCueBindings(resolvedSpec, adaptedEvents, clipName, ch.cue)) {
        if (b.preset === "weapon_charge") {
          recordPreset(b, { strength: fade, u, fade, window: ch });
        }
      }
    }
    if (t >= ch.start && t <= ch.sigilEnd) {
      const alpha = t < ch.end ? smoothstep(ch.start, ch.start + 0.2, t) : 1 - smoothstep(Math.max(ch.end, ch.sigilEnd - 0.35), ch.sigilEnd, t);
      for (const b of resolveCueBindings(resolvedSpec, adaptedEvents, clipName, ch.cue)) {
        if (b.preset === "ground_sigil") {
          recordPreset(b, { strength: alpha, alpha, window: ch });
        }
      }
    }
  }

  for (const sw of w.swingWindows) {
    if (t >= sw.start && t <= sw.end) {
      const fade = t <= sw.peak ? smoothstep(sw.start, sw.start + 0.08, t) : 1 - smoothstep(sw.peak, sw.end, t);
      const u = clamp01((t - sw.start) / Math.max(sw.peak - sw.start, 0.05));
      for (const b of resolveCueBindings(resolvedSpec, adaptedEvents, clipName, sw.cue)) {
        recordPreset(b, { strength: fade, fade, u, window: sw });
      }
    }
  }

  for (const h of w.hitEvents) {
    if (t >= h.start && t <= h.end) {
      const age = t - h.start;
      const p = clamp01(age / Math.max(h.end - h.start, 0.1));
      for (const b of resolveCueBindings(resolvedSpec, adaptedEvents, clipName, h.cue)) {
        recordPreset(b, { strength: 1 - p, age, p, window: h });
      }
    }
  }

  for (const ds of w.dashWindows) {
    if (t >= ds.start && t <= ds.end) {
      const env = t < ds.start + 0.1 ? smoothstep(ds.start, ds.start + 0.1, t) : 1 - smoothstep(ds.end - 0.15, ds.end, t);
      for (const b of resolveCueBindings(resolvedSpec, adaptedEvents, clipName, ds.cue)) {
        recordPreset(b, { strength: env, env, window: ds });
      }
    }
  }

  for (const fs of w.footstepEvents) {
    if (t >= fs.start && t <= fs.end) {
      const age = t - fs.start;
      const p = clamp01(age / Math.max(fs.end - fs.start, 0.08));
      for (const b of resolveCueBindings(resolvedSpec, adaptedEvents, clipName, fs.cue)) {
        recordPreset(b, { strength: 1 - p, age, p, window: fs });
      }
    }
  }

  return { active: Object.keys(activePresets).length > 0, clip, presets: activePresets };
}

function hexToQVec3(hex, boost = 1.0) {
  const c = new T.Color(hex);
  return new QVec3(c.r * boost, c.g * boost, c.b * boost);
}

function hexToQVec4(hex, boost = 1.0, alpha = 1.0) {
  const c = new T.Color(hex);
  return new QVec4(c.r * boost, c.g * boost, c.b * boost, alpha);
}

/**
 * 6+ Declarative VFX Presets synchronized with `maxa.vfx-events/v1` and `vfx-preset-spec/v1`:
 *  - weapon_charge
 *  - blade_ribbon
 *  - ground_sigil
 *  - impact_burst
 *  - dash_slipstream
 *  - hitstop_shake
 *  - footstep_dust
 */
export async function mountVfxPresets(ctx, host, eventsInput = {}, presetSpecInput = null) {
  const { rootObject, mixer, animations = [], state } = ctx;
  const vfCfg = ctx.config?.capabilities?.vfx || {};

  let rawEvents = eventsInput;
  let rawSpec = presetSpecInput;
  if (rawEvents && typeof rawEvents === "object" && !rawEvents.schema && !rawEvents.clips && ("events" in rawEvents || "presetSpec" in rawEvents)) {
    rawSpec = rawSpec ?? rawEvents.presetSpec ?? null;
    rawEvents = rawEvents.events ?? {};
  } else if (rawEvents?.schema === "maxa.vfx-preset-spec/v1" || rawEvents?.schema === "vfx-preset-spec/v1") {
    rawSpec = rawSpec ?? rawEvents;
    rawEvents = vfCfg.events || {};
  }
  if (!rawSpec && vfCfg.presetSpec) rawSpec = vfCfg.presetSpec;

  const adapted = adaptVfxEvents(rawEvents || {});
  const spec = resolveVfxPresetSpec(rawSpec, adapted);
  const pal = spec.palette;
  const texCfg = spec.textures;
  const rootName = adapted.root || "root";
  const defaultWeaponSocket = adapted.sockets.weapon || DEFAULT_SOCKETS.weapon;

  const glowTex = host.loadTexture(texCfg.glow);
  const streakTex = host.loadTexture(texCfg.streak);
  const sparkTex = host.loadTexture(texCfg.spark);
  const smokeTex = host.loadTexture(texCfg.smoke);
  const flipTex = host.loadTexture(texCfg.flipbook);

  const geos = [];
  const mats = [];
  const group = new T.Group();
  group.name = "__maxa_vfx_presets__";
  host.vfxRoot.add(group);

  // --- 1. weapon_charge (weapon aura + quarks inward droplets) ---
  const chGroup = new T.Group();
  group.add(chGroup);
  const sigilMat = createSdfSigilMaterial({
    style: 1,
    coreColor: pal.core,
    primaryColor: pal.primary,
    secondaryColor: pal.glow,
  });
  mats.push(sigilMat);
  const chSigilGeo = new T.PlaneGeometry(1.15, 1.15);
  geos.push(chSigilGeo);
  const chSigil = new T.Mesh(chSigilGeo, sigilMat);
  chGroup.add(chSigil);

  const chargePs = host.createParticles(
    {
      duration: 1.0,
      looping: true,
      startLife: new IntervalValue(0.28, 0.45),
      startSpeed: new IntervalValue(-2.1, -1.2),
      startSize: new IntervalValue(0.08, 0.16),
      startColor: new ConstantColor(hexToQVec4(pal.primary, 2.3, 0.95)),
      worldSpace: false,
      emissionOverTime: new ConstantValue(34),
      shape: new SphereEmitter({ radius: 0.95, thickness: 0.35 }),
      material: new T.MeshBasicMaterial({
        map: glowTex,
        transparent: true,
        blending: T.AdditiveBlending,
        depthWrite: false,
      }),
      renderMode: RenderMode.BillBoard,
      behaviors: [
        new ColorOverLife(
          new Gradient(
            [
              [hexToQVec3(pal.primary, 2.2), 0],
              [hexToQVec3(pal.glow, 2.3), 1],
            ],
            [
              [0.0, 0],
              [1.0, 0.35],
              [0.0, 1],
            ]
          )
        ),
        new SizeOverLife(new PiecewiseBezier([[new Bezier(0.6, 1.0, 0.7, 0.15), 0]])),
      ],
    },
    chGroup
  );
  mats.push(chargePs.material);

  // --- 2. blade_ribbon (dual-socket Catmull-Rom ribbon + sculpted sweep arc) ---
  const ribbonMat = createEnergyRibbonMaterial(host.atlas.noise, {
    colorOuter: pal.secondary,
    colorMid: pal.primary,
    colorHot: pal.core,
    scrollSpeed: 3.2,
    hdrBoost: 1.85,
  });
  ribbonMat.alphaMap = streakTex;
  mats.push(ribbonMat);

  const trackerR = host.createBladeTracker({
    targetRoot: rootObject,
    socketName: defaultWeaponSocket,
    tipNode: adapted.sockets.blade_tip,
    baseNode: adapted.sockets.blade_base,
    tipOffset: adapted.tipOffset,
    baseOffset: adapted.baseOffset,
    material: ribbonMat,
  });
  const leftWeaponSocket = adapted.sockets.weapon_l || DEFAULT_SOCKETS.weapon_l;
  const trackerL = host.createBladeTracker({
    targetRoot: rootObject,
    socketName: leftWeaponSocket,
    tipNode: adapted.sockets.blade_tip_l || null,
    baseNode: adapted.sockets.blade_base_l || null,
    tipOffset: adapted.tipOffset,
    baseOffset: adapted.baseOffset,
    material: ribbonMat,
  });

  const sweepGeo = createArcRibbonGeometry({
    radiusStart: 1.0,
    radiusEnd: 2.25,
    width: 0.72,
    arcAngle: Math.PI * 1.15,
    bankAngle: 0.36,
    widthTaper: 0.78,
  });
  geos.push(sweepGeo);
  const sweepMat = createEnergyRibbonMaterial(host.atlas.noise, {
    colorOuter: pal.secondary,
    colorMid: pal.primary,
    colorHot: pal.core,
    scrollSpeed: 2.6,
    hdrBoost: 1.75,
  });
  mats.push(sweepMat);
  const sweepArc = new T.Mesh(sweepGeo, sweepMat);
  sweepArc.frustumCulled = false;
  group.add(sweepArc);

  // --- 3. ground_sigil (curl flowmap vortex + arcane seal) ---
  const sigilGroup = new T.Group();
  group.add(sigilGroup);
  const vortexGeo = createPolarRingGeometry(0.18, 1.45, 72, 8, 0.03);
  geos.push(vortexGeo);
  const vortexMat = createGroundVortexMaterial(host.atlas.noise, {
    flowTex: host.atlas.flowmap,
    colorOuter: pal.secondary,
    colorMid: pal.primary,
    colorInner: pal.glow,
    colorHot: pal.core,
    swirlTwist: 2.8,
    spinSpeed: 1.8,
    hdrBoost: 1.55,
    additive: true,
  });
  mats.push(vortexMat);
  const vortexMesh = new T.Mesh(vortexGeo, vortexMat);
  sigilGroup.add(vortexMesh);

  const groundSealMat = createSdfSigilMaterial({
    style: 2,
    coreColor: pal.core,
    primaryColor: pal.primary,
    secondaryColor: pal.glow,
    spinDir: -1.0,
  });
  mats.push(groundSealMat);
  const groundSealGeo = new T.PlaneGeometry(2.3, 2.3);
  geos.push(groundSealGeo);
  const groundSeal = new T.Mesh(groundSealGeo, groundSealMat);
  groundSeal.rotation.x = -Math.PI / 2;
  groundSeal.position.y = 0.015;
  sigilGroup.add(groundSeal);

  // --- 4. impact_burst (shockwave dome + 4x4 flipbook + directional sparks) ---
  const impGroup = new T.Group();
  group.add(impGroup);
  const impRingGeo = createPolarRingGeometry(0.42, 1.35, 72, 10, 0.08);
  geos.push(impRingGeo);
  const impRingMat = createGroundVortexMaterial(host.atlas.noise, {
    flowTex: host.atlas.flowmap,
    colorOuter: pal.secondary,
    colorMid: pal.primary,
    colorInner: pal.glow,
    colorHot: pal.core,
    swirlTwist: 1.2,
    spinSpeed: 2.2,
    radialSpeed: 1.15,
    hdrBoost: 1.9,
    additive: true,
  });
  mats.push(impRingMat);
  const impRing = new T.Mesh(impRingGeo, impRingMat);
  impGroup.add(impRing);

  const domeGeo = createEnergyDomeGeometry(1.05, 48, 24);
  geos.push(domeGeo);
  const domeMat = createEnergyDomeMaterial(host.atlas.noise, {
    depthShared: host.depthShared,
    colorBase: pal.secondary,
    colorRim: pal.primary,
    colorHot: pal.core,
    hdrBoost: 1.75,
  });
  mats.push(domeMat);
  const domeMesh = new T.Mesh(domeGeo, domeMat);
  impGroup.add(domeMesh);

  const flipPs = host.createParticles(
    {
      duration: 0.75,
      looping: false,
      startLife: new IntervalValue(0.38, 0.65),
      startSpeed: new IntervalValue(1.8, 4.2),
      startSize: new IntervalValue(0.32, 0.68),
      startColor: new ConstantColor(hexToQVec4(pal.primary, 2.1, 1.0)),
      worldSpace: true,
      emissionOverTime: new ConstantValue(0),
      emissionBursts: [{ time: 0, count: new ConstantValue(18), cycle: 1, interval: 0, probability: 1 }],
      shape: new ConeEmitter({ radius: 0.35, angle: Math.PI * 0.42 }),
      uTileCount: 4,
      vTileCount: 4,
      softParticles: true,
      softNearFade: 0.05,
      softFarFade: 0.45,
      material: new T.MeshBasicMaterial({
        map: flipTex,
        transparent: true,
        blending: T.AdditiveBlending,
        depthWrite: false,
      }),
      renderMode: RenderMode.BillBoard,
      behaviors: [
        new FrameOverLife(new PiecewiseBezier([[new Bezier(0, 5, 11, 15), 0]])),
        new ApplyForce(new QVec3(0, -1, 0), new ConstantValue(6.5)),
        new ColorOverLife(
          new Gradient(
            [
              [hexToQVec3(pal.primary, 2.2), 0],
              [hexToQVec3(pal.secondary, 1.5), 1],
            ],
            [
              [1, 0],
              [0.9, 0.45],
              [0, 1],
            ]
          )
        ),
      ],
    },
    impGroup
  );
  flipPs.pause();
  mats.push(flipPs.material);

  const sparkPs = host.createParticles(
    {
      duration: 0.65,
      looping: false,
      startLife: new IntervalValue(0.26, 0.52),
      startSpeed: new IntervalValue(2.6, 5.8),
      startSize: new IntervalValue(0.1, 0.24),
      startColor: new ConstantColor(hexToQVec4(pal.glow, 2.4, 1.0)),
      worldSpace: true,
      emissionOverTime: new ConstantValue(0),
      emissionBursts: [{ time: 0, count: new ConstantValue(26), cycle: 1, interval: 0, probability: 1 }],
      shape: new SphereEmitter({ radius: 0.25, thickness: 0.2 }),
      material: new T.MeshBasicMaterial({
        map: sparkTex,
        transparent: true,
        blending: T.AdditiveBlending,
        depthWrite: false,
      }),
      renderMode: RenderMode.StretchedBillBoard,
      speedFactor: 0.35,
      lengthFactor: 1.6,
      behaviors: [
        new ApplyForce(new QVec3(0, -1, 0), new ConstantValue(8.0)),
        new SizeOverLife(new PiecewiseBezier([[new Bezier(1.0, 0.9, 0.4, 0.05), 0]])),
        new ColorOverLife(
          new Gradient(
            [
              [hexToQVec3(pal.core, 2.4), 0],
              [hexToQVec3(pal.primary, 2.2), 1],
            ],
            [
              [1, 0],
              [0, 1],
            ]
          )
        ),
      ],
    },
    impGroup
  );
  sparkPs.pause();
  mats.push(sparkPs.material);

  // --- 5. dash_slipstream (muzzle ring + backward billow mist) ---
  const dsGroup = new T.Group();
  group.add(dsGroup);
  const muzzleGeo = createMuzzleRingGeometry(0.75, 0.42, Math.PI * 1.6, 48);
  geos.push(muzzleGeo);
  const muzzleMat = createEnergyRibbonMaterial(host.atlas.noise, {
    colorOuter: pal.secondary,
    colorMid: pal.primary,
    colorHot: pal.core,
    scrollSpeed: 4.2,
    hdrBoost: 1.5,
  });
  mats.push(muzzleMat);
  const muzzleRing = new T.Mesh(muzzleGeo, muzzleMat);
  muzzleRing.position.set(0, 1.02, 0.15);
  dsGroup.add(muzzleRing);

  const dashSmokePs = host.createParticles(
    {
      duration: 0.75,
      looping: true,
      startLife: new IntervalValue(0.28, 0.46),
      startSpeed: new IntervalValue(1.6, 3.2),
      startSize: new IntervalValue(0.32, 0.62),
      startColor: new ConstantColor(hexToQVec4(pal.primary, 1.5, 0.72)),
      worldSpace: true,
      emissionOverTime: new ConstantValue(38),
      shape: new ConeEmitter({ radius: 0.45, angle: Math.PI * 0.2 }),
      softParticles: true,
      softNearFade: 0.08,
      softFarFade: 0.55,
      material: new T.MeshBasicMaterial({
        map: smokeTex,
        transparent: true,
        blending: T.AdditiveBlending,
        depthWrite: false,
      }),
      renderMode: RenderMode.BillBoard,
      behaviors: [
        new SizeOverLife(new PiecewiseBezier([[new Bezier(0.4, 0.9, 1.15, 0.1), 0]])),
        new ColorOverLife(
          new Gradient(
            [
              [hexToQVec3(pal.primary, 1.8), 0],
              [hexToQVec3(pal.smoke, 1.4), 1],
            ],
            [
              [0.7, 0],
              [0, 1],
            ]
          )
        ),
      ],
    },
    dsGroup
  );
  dashSmokePs.emitter.rotation.x = -Math.PI / 2;
  dashSmokePs.emitter.position.set(0, 0.42, -0.15);
  mats.push(dashSmokePs.material);

  // --- 6. footstep_dust (ground contact dust ring + subtle puff) ---
  const footGroup = new T.Group();
  group.add(footGroup);
  const footRingGeo = createPolarRingGeometry(0.08, 0.45, 48, 6, 0.02);
  geos.push(footRingGeo);
  const footRingMat = createGroundVortexMaterial(host.atlas.noise, {
    flowTex: host.atlas.flowmap,
    colorOuter: pal.smoke,
    colorMid: pal.secondary,
    colorInner: pal.primary,
    colorHot: pal.glow,
    swirlTwist: 0.6,
    spinSpeed: 1.0,
    radialSpeed: 0.9,
    hdrBoost: 1.1,
    additive: false,
  });
  mats.push(footRingMat);
  const footRing = new T.Mesh(footRingGeo, footRingMat);
  footGroup.add(footRing);

  const wp = new T.Vector3();
  const rp = new T.Vector3();
  const fp = new T.Vector3();
  const impWorld = new T.Vector3();
  const qTmp = new T.Quaternion();
  const bladeOff = new T.Vector3(0, 0.35, 0.12);
  let prevClip = "";
  let prevTime = 0;

  function activeAction() {
    if (!mixer || !state.clip) return null;
    const cl = animations.find((a) => a.name === state.clip);
    return cl ? mixer.existingAction(cl) : null;
  }

  function readNodeWorldPos(nodeName, fallbackPos, offset = null) {
    const node = nodeName && rootObject?.getObjectByName(nodeName);
    if (node) {
      node.getWorldPosition(wp);
      if (offset) {
        node.getWorldQuaternion(qTmp);
        wp.add(offset.clone().applyQuaternion(qTmp));
      }
      return wp;
    }
    return wp.copy(fallbackPos);
  }

  function resetAll() {
    chGroup.visible = false;
    sweepArc.visible = false;
    sigilGroup.visible = false;
    impGroup.visible = false;
    dsGroup.visible = false;
    footGroup.visible = false;
    trackerR.reset();
    trackerL.reset();
    flipPs.stop();
    sparkPs.stop();
    chargePs.pause();
    dashSmokePs.pause();
    host.flashDummy(0);
    host.clearImpactPost();
    prevTime = 0;
  }
  resetAll();

  const offTrig = ctx.onTrigger((id) => {
    if (id === "__reset__") resetAll();
  });

  function update(dt, elapsed) {
    const clip = state.clip || "";
    const t = state.clipTime || 0;

    if (clip !== prevClip || t < prevTime - 0.05) {
      trackerR.reset();
      trackerL.reset();
      flipPs.stop();
      sparkPs.stop();
      chargePs.stop();
      dashSmokePs.stop();
      host.clearImpactPost();
    }

    rootObject?.updateMatrixWorld(true);
    const rNode = rootObject?.getObjectByName(rootName);
    if (rNode) rNode.getWorldPosition(rp);
    else rp.set(0, 0, 0);

    const evalState = evaluateClipVfxState(adapted, spec, clip, t);
    const pMap = evalState.presets;
    let dummyHit = 0;

    // 1) weapon_charge
    const ch = pMap.weapon_charge;
    chGroup.visible = Boolean(ch);
    if (ch) {
      chargePs.play();
      const chPos = readNodeWorldPos(
        ch.socketNode,
        new T.Vector3(rp.x - 0.3, rp.y + 1.15, rp.z + 0.55),
        bladeOff
      );
      chGroup.position.copy(chPos);
      chGroup.updateMatrixWorld(true);
      chSigil.lookAt(ctx.camera.position);
      chSigil.scale.setScalar((0.55 + ch.u * 0.75) * ch.scale);
      sigilMat.uniforms.uTime.value = t * 2.2;
      sigilMat.uniforms.uIntensity.value = (0.55 + ch.u * 1.15) * ch.fade * ch.intensity;
      if (prevClip !== clip || t < prevTime || Math.abs(t - prevTime) > 0.08) {
        chargePs.restart();
        for (let k = 0; k < 5; k++) host.batchedRenderer.update(0.05);
      }
    } else {
      chargePs.stop();
    }

    // 2) ground_sigil
    const sg = pMap.ground_sigil;
    sigilGroup.visible = Boolean(sg);
    if (sg) {
      sigilGroup.position.set(rp.x, 0.025, rp.z);
      sigilGroup.scale.setScalar(sg.scale);
      vortexMat.uniforms.uTime.value = elapsed;
      vortexMat.uniforms.uOpacity.value = clamp01(0.88 * sg.alpha * sg.intensity);
      vortexMat.uniforms.uDissolve.value = (1 - sg.alpha) * 0.65;
      groundSealMat.uniforms.uTime.value = t * 1.4;
      groundSealMat.uniforms.uIntensity.value = 0.95 * sg.alpha * sg.intensity;
    }

    // 3) blade_ribbon
    const br = pMap.blade_ribbon;
    if (br) {
      const act = activeAction();
      const useLeft = br.socketRef === "weapon_l" || br.socketNode === leftWeaponSocket;
      const activeTracker = useLeft ? trackerL : trackerR;
      const idleTracker = useLeft ? trackerR : trackerL;
      idleTracker.reset();
      activeTracker.sample(t, act, mixer, Math.min(0.24, Math.max(0.14, br.window.end - br.window.start)));
      ribbonMat.uniforms.uTime.value = elapsed;
      ribbonMat.uniforms.uOpacity.value = clamp01(br.fade * 0.95 * br.intensity);
      ribbonMat.uniforms.uDissolve.value = (1 - br.fade) * 0.55;

      sweepArc.visible = true;
      sweepArc.scale.setScalar(br.scale);
      sweepArc.position.set(rp.x - 0.1, 1.24 - br.u * 0.42, rp.z + 0.45);
      sweepArc.rotation.set(0.5 - br.u * 0.62, Math.PI * 0.75 - br.u * Math.PI * 1.05, -0.42);
      sweepMat.uniforms.uTime.value = elapsed;
      sweepMat.uniforms.uOpacity.value = clamp01(br.fade * 0.85 * br.intensity);
      sweepMat.uniforms.uDissolve.value = (1 - br.fade) * 0.6;
    } else {
      trackerR.reset();
      trackerL.reset();
      sweepArc.visible = false;
    }

    // 4 & 6) impact_burst + hitstop_shake
    const imp = pMap.impact_burst;
    const hs = pMap.hitstop_shake;
    const hitActive = imp || hs;
    impGroup.visible = Boolean(imp);
    if (hitActive) {
      const ref = imp || hs;
      const age = ref.age;
      const p = ref.p;
      const dOff = vfCfg.dummyOffset || [-0.35, 0, 1.45];
      const gFx = ref.window.groundFxLocal;
      if (gFx) {
        impWorld.set(rp.x + gFx[0], gFx[1] ?? 0.03, rp.z + gFx[2]);
      } else {
        impWorld.set(rp.x + dOff[0] * 0.8, 0.9, rp.z + dOff[2] * 0.78);
      }

      if (imp) {
        impGroup.position.copy(impWorld);
        impGroup.updateMatrixWorld(true);
        const sRing = 2.1 * imp.scale * easeOutExpo(p);
        impRing.scale.setScalar(0.32 * imp.scale + sRing);
        impRingMat.uniforms.uTime.value = elapsed;
        impRingMat.uniforms.uOpacity.value = clamp01(Math.pow(1 - p, 1.2) * imp.intensity);
        impRingMat.uniforms.uDissolve.value = p * 0.78;

        const dP = clamp01(age / 0.24);
        domeMesh.visible = dP < 1;
        domeMesh.scale.setScalar((0.45 + dP * 1.75) * imp.scale);
        domeMat.uniforms.uTime.value = elapsed;
        domeMat.uniforms.uOpacity.value = clamp01((1 - dP) * 0.85 * imp.intensity);

        const crossed = collectCrossedCues([{ id: "impact", at: ref.window.start }], prevTime, t, 0.35);
        const jumpedIn = prevClip !== clip || t < prevTime || Math.abs(t - prevTime) > 0.25;
        const pausedSeek = dt === 0 && (prevClip !== clip || t !== prevTime);
        if ((pausedSeek && age > 0) || (jumpedIn && age >= 0.12)) {
          flipPs.restart();
          sparkPs.restart();
          const steps = Math.min(45, Math.max(1, Math.round(age / 0.02)));
          const stepDt = age / steps;
          for (let k = 0; k < steps; k++) host.batchedRenderer.update(stepDt);
        } else if (crossed.length > 0 || (jumpedIn && age < 0.12)) {
          flipPs.restart();
          sparkPs.restart();
        }
      }

      if (hs) {
        const crossedHs = collectCrossedCues([{ id: "hitstop", at: ref.window.start }], prevTime, t, 0.35);
        if (crossedHs.length > 0) {
          host.hitstop(hs.hit_stop_ms ?? 55);
          host.shakeCamera((hs.shake_trauma ?? 0.35) * hs.intensity);
        }
        const waveP = clamp01(age / 0.36);
        host.triggerImpactPost(impWorld, {
          shockwaveProgress: waveP,
          shockwaveStrength: waveP < 1 ? (1 - waveP) * 1.05 * hs.intensity : 0,
          chroma: age < 0.2 ? (1 - age / 0.2) * 0.007 * hs.intensity : 0,
          flash: age < 0.14 ? (1 - age / 0.14) * 0.45 * hs.intensity : 0,
          washColorA: pal.primary,
          washColorB: pal.core,
          colorWash: age < 0.12 ? (1 - age / 0.12) * 0.22 * hs.intensity : 0,
        });
      }

      dummyHit = clamp01(1 - age / 0.34) * (ref.intensity ?? 1.0);
    } else {
      host.clearImpactPost();
    }

    // 5) dash_slipstream
    const ds = pMap.dash_slipstream;
    dsGroup.visible = Boolean(ds);
    if (ds) {
      dsGroup.position.set(rp.x, 0, rp.z);
      dsGroup.scale.setScalar(ds.scale);
      dsGroup.updateMatrixWorld(true);
      muzzleMat.uniforms.uTime.value = elapsed;
      muzzleMat.uniforms.uOpacity.value = clamp01(0.85 * ds.env * ds.intensity);
      muzzleRing.scale.setScalar(0.85 + 0.15 * Math.sin(elapsed * 18));
      dashSmokePs.play();
      if (prevClip !== clip || t < prevTime || Math.abs(t - prevTime) > 0.12) {
        for (let k = 0; k < 5; k++) host.batchedRenderer.update(0.05);
      }
    } else {
      dashSmokePs.stop();
    }

    // 7) footstep_dust
    const fs = pMap.footstep_dust;
    footGroup.visible = Boolean(fs);
    if (fs) {
      const fNode = rootObject?.getObjectByName(fs.socketNode);
      if (fNode) {
        fNode.getWorldPosition(fp);
        footGroup.position.set(fp.x, 0.02, fp.z);
      } else {
        footGroup.position.set(rp.x, 0.02, rp.z);
      }
      footRing.scale.setScalar((0.35 + fs.p * 1.15) * fs.scale);
      footRingMat.uniforms.uTime.value = elapsed;
      footRingMat.uniforms.uOpacity.value = clamp01((1 - fs.p) * 0.72 * fs.intensity);
      footRingMat.uniforms.uDissolve.value = fs.p * 0.8;
    }

    host.flashDummy(dummyHit, 1, pal.primary);
    prevClip = clip;
    prevTime = t;
  }

  function dispose() {
    offTrig();
    resetAll();
    trackerR.dispose();
    trackerL.dispose();
    host.destroyParticles(chargePs);
    host.destroyParticles(flipPs);
    host.destroyParticles(sparkPs);
    host.destroyParticles(dashSmokePs);
    host.vfxRoot.remove(group);
    for (const g of geos) g.dispose();
    for (const m of mats) m.dispose();
  }

  return {
    update,
    dispose,
    adaptedEvents: adapted,
    presetSpec: spec,
  };
}
