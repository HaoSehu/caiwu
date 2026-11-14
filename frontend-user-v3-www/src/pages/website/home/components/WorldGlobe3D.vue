<template>
  <div
    ref="hostRef"
    class="world-globe-3d"
    role="img"
    :aria-label="ariaLabel"
  ></div>
</template>

<script setup>
import { onBeforeUnmount, onMounted, ref, watch } from "vue";

const props = defineProps({
  markers: {
    type: Array,
    default: () => [],
  },
  focus: {
    type: Object,
    default: null,
  },
  ariaLabel: {
    type: String,
    default: "3D 点阵地球",
  },
});

const emit = defineEmits(["ready", "fail"]);

const hostRef = ref(null);

const DEG = Math.PI / 180;
const DEFAULT_TILT = 0.34;
const AUTO_SPIN_SPEED = 0.00016; // 弧度/毫秒
const FRAME_MS = 1000 / 30;
const LOAD_TIMEOUT_MS = 15000;
// 模型点阵的经度朝向偏移，由 land-mask 匹配标定；模型由 Globestudio 导出（MIT）
const LON_OFFSET = 90;
const SPHERE_RADIUS = 2;
const REDUCED_MOTION =
  typeof window !== "undefined" &&
  typeof window.matchMedia === "function" &&
  window.matchMedia("(prefers-reduced-motion: reduce)").matches;

let gl = null;
let canvas = null;
let markerCanvas = null;
let markerCtx = null;
let meshProgram = null;
let meshLocations = null;
let primitives = [];
let raf = null;
let lastFrame = 0;
let spin = 0;
let spinTarget = 0;
let tilt = DEFAULT_TILT;
let tiltTarget = DEFAULT_TILT;
let autoSpin = true;
let running = false;
let visible = false;
let disposed = false;
let hidden = false;
let resizeObserver = null;
let stageObserver = null;
let viewportWidth = 0;
let viewportHeight = 0;
let markerPoints = [];
let themeColors = null;
let loadAbort = null;
let loadTimer = null;
let loadFailed = false;

/* ---------------- 矩阵 ---------------- */

function multiply(a, b) {
  const out = new Float32Array(16);
  for (let column = 0; column < 4; column += 1) {
    for (let row = 0; row < 4; row += 1) {
      let sum = 0;
      for (let k = 0; k < 4; k += 1) {
        sum += a[k * 4 + row] * b[column * 4 + k];
      }
      out[column * 4 + row] = sum;
    }
  }
  return out;
}

function perspective(fovy, aspect, near, far) {
  const f = 1 / Math.tan(fovy / 2);
  const nf = 1 / (near - far);
  return new Float32Array([
    f / aspect, 0, 0, 0,
    0, f, 0, 0,
    0, 0, (far + near) * nf, -1,
    0, 0, 2 * far * near * nf, 0,
  ]);
}

function rotateX(angle) {
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  return new Float32Array([
    1, 0, 0, 0,
    0, c, s, 0,
    0, -s, c, 0,
    0, 0, 0, 1,
  ]);
}

function rotateY(angle) {
  const c = Math.cos(angle);
  const s = Math.sin(angle);
  return new Float32Array([
    c, 0, -s, 0,
    0, 1, 0, 0,
    s, 0, c, 0,
    0, 0, 0, 1,
  ]);
}

function translationZ(z) {
  return new Float32Array([
    1, 0, 0, 0,
    0, 1, 0, 0,
    0, 0, 1, 0,
    0, 0, z, 1,
  ]);
}

function buildMvp(aspect) {
  const projection = perspective(38 * DEG, aspect, 0.1, 100);
  const view = translationZ(-7.4);
  const model = multiply(rotateX(tilt), rotateY(spin));
  return multiply(multiply(projection, view), model);
}

/* ---------------- 颜色令牌 ---------------- */

function parseHexColor(value) {
  const hex = String(value || "").trim().replace("#", "");
  if (!/^[0-9a-f]{6}$/i.test(hex)) return null;
  return [
    parseInt(hex.slice(0, 2), 16),
    parseInt(hex.slice(2, 4), 16),
    parseInt(hex.slice(4, 6), 16),
  ];
}

function resolveThemeColor(token, fallbackHex) {
  if (typeof document === "undefined") return parseHexColor(fallbackHex);
  const value = getComputedStyle(document.documentElement)
    .getPropertyValue(token)
    .trim();
  return parseHexColor(value) || parseHexColor(fallbackHex);
}

function readThemeColors() {
  return {
    // theme.css 是品牌色唯一真源；WebGL 取不到 SCSS 变量，运行时读对应 token
    brand: resolveThemeColor("--td-brand-color-6", "#165dff"),
    grid: resolveThemeColor("--td-brand-color-3", "#94bfff"),
    marker: resolveThemeColor("--td-warning-color-5", "#faad33"),
  };
}

/* ---------------- GL 基础 ---------------- */

function compile(type, source) {
  const shader = gl.createShader(type);
  gl.shaderSource(shader, source);
  gl.compileShader(shader);
  if (!gl.getShaderParameter(shader, gl.COMPILE_STATUS)) {
    throw new Error(gl.getShaderInfoLog(shader) || "shader error");
  }
  return shader;
}

function createProgram(vertexSource, fragmentSource) {
  const program = gl.createProgram();
  const vertexShader = compile(gl.VERTEX_SHADER, vertexSource);
  const fragmentShader = compile(gl.FRAGMENT_SHADER, fragmentSource);
  gl.attachShader(program, vertexShader);
  gl.attachShader(program, fragmentShader);
  gl.linkProgram(program);
  if (!gl.getProgramParameter(program, gl.LINK_STATUS)) {
    throw new Error(gl.getProgramInfoLog(program) || "program link error");
  }
  gl.deleteShader(vertexShader);
  gl.deleteShader(fragmentShader);
  return program;
}

function setupPrograms() {
  meshProgram = createProgram(
    `attribute vec3 aPosition;
     uniform mat4 uMvp;
     void main() {
       gl_Position = uMvp * vec4(aPosition, 1.0);
     }`,
    `precision mediump float;
     uniform vec4 uColor;
     void main() {
       gl_FragColor = uColor;
     }`,
  );
  meshLocations = {
    position: gl.getAttribLocation(meshProgram, "aPosition"),
    mvp: gl.getUniformLocation(meshProgram, "uMvp"),
    color: gl.getUniformLocation(meshProgram, "uColor"),
  };
}

/* ---------------- GLB 解析 ---------------- */

const COMPONENT_FLOAT = 5126;
const COMPONENT_UINT32 = 5125;
const COMPONENT_UINT16 = 5123;
const COMPONENT_UINT8 = 5121;
const GLB_MAGIC = 0x46546c67;
const CHUNK_JSON = 0x4e4f534a;
const CHUNK_BIN = 0x004e4942;

function readAccessor(json, binary, index) {
  const accessor = json.accessors[index];
  const bufferView = json.bufferViews[accessor.bufferView];
  const byteOffset =
    (bufferView.byteOffset || 0) + (accessor.byteOffset || 0);
  const components =
    accessor.type === "VEC3" ? 3 : accessor.type === "SCALAR" ? 1 : 0;
  if (!components) throw new Error(`不支持的 accessor 类型：${accessor.type}`);
  const componentSize =
    accessor.componentType === COMPONENT_FLOAT ||
    accessor.componentType === COMPONENT_UINT32
      ? 4
      : accessor.componentType === COMPONENT_UINT16
        ? 2
        : accessor.componentType === COMPONENT_UINT8
          ? 1
          : 0;
  if (!componentSize) {
    throw new Error(`不支持的 accessor 分量类型：${accessor.componentType}`);
  }
  const stride = bufferView.byteStride || componentSize * components;
  const data = new DataView(binary.buffer, binary.byteOffset + byteOffset);
  const total = accessor.count * components;

  if (accessor.componentType === COMPONENT_FLOAT) {
    const out = new Float32Array(total);
    for (let i = 0; i < accessor.count; i += 1) {
      for (let c = 0; c < components; c += 1) {
        out[i * components + c] = data.getFloat32(i * stride + c * 4, true);
      }
    }
    return out;
  }

  const out =
    accessor.componentType === COMPONENT_UINT32
      ? new Uint32Array(total)
      : accessor.componentType === COMPONENT_UINT16
        ? new Uint16Array(total)
        : new Uint8Array(total);
  for (let i = 0; i < accessor.count; i += 1) {
    for (let c = 0; c < components; c += 1) {
      const offset = i * stride + c * componentSize;
      out[i * components + c] =
        accessor.componentType === COMPONENT_UINT32
          ? data.getUint32(offset, true)
          : accessor.componentType === COMPONENT_UINT16
            ? data.getUint16(offset, true)
            : data.getUint8(offset);
    }
  }
  return out;
}

function accessorIndexType(json, index) {
  const componentType = json.accessors[index].componentType;
  if (componentType === COMPONENT_UINT32) return gl.UNSIGNED_INT;
  if (componentType === COMPONENT_UINT16) return gl.UNSIGNED_SHORT;
  if (componentType === COMPONENT_UINT8) return gl.UNSIGNED_BYTE;
  throw new Error(`不支持的索引类型：${componentType}`);
}

function normalizeColor(color) {
  return [color[0] / 255, color[1] / 255, color[2] / 255];
}

function buildHexDots(json, binary, primitive) {
  if (primitive.indices == null) return null;
  const source = readAccessor(json, binary, primitive.attributes.POSITION);
  const sourceIndices = readAccessor(json, binary, primitive.indices);
  const vertexCount = source.length / 3;
  if (!vertexCount || !sourceIndices.length) return null;

  const parent = new Int32Array(vertexCount);
  for (let i = 0; i < vertexCount; i += 1) parent[i] = i;
  function find(index) {
    let current = index;
    while (parent[current] !== current) {
      parent[current] = parent[parent[current]];
      current = parent[current];
    }
    return current;
  }
  function union(a, b) {
    const rootA = find(a);
    const rootB = find(b);
    if (rootA !== rootB) parent[rootB] = rootA;
  }
  for (let i = 0; i < sourceIndices.length; i += 3) {
    union(sourceIndices[i], sourceIndices[i + 1]);
    union(sourceIndices[i + 1], sourceIndices[i + 2]);
  }

  const sums = new Map();
  for (let vertex = 0; vertex < vertexCount; vertex += 1) {
    const root = find(vertex);
    const entry = sums.get(root) || { x: 0, y: 0, z: 0, count: 0 };
    entry.x += source[vertex * 3];
    entry.y += source[vertex * 3 + 1];
    entry.z += source[vertex * 3 + 2];
    entry.count += 1;
    sums.set(root, entry);
  }

  const centers = new Map();
  sums.forEach((entry, root) => {
    centers.set(root, {
      x: entry.x / entry.count,
      y: entry.y / entry.count,
      z: entry.z / entry.count,
      radius: 0,
      count: 0,
    });
  });
  for (let vertex = 0; vertex < vertexCount; vertex += 1) {
    const center = centers.get(find(vertex));
    if (!center) continue;
    const dx = source[vertex * 3] - center.x;
    const dy = source[vertex * 3 + 1] - center.y;
    const dz = source[vertex * 3 + 2] - center.z;
    center.radius += Math.hypot(dx, dy, dz);
    center.count += 1;
  }

  const positions = [];
  const indices = [];
  centers.forEach((center) => {
    if (center.count < 3) return;
    const length = Math.hypot(center.x, center.y, center.z) || 1;
    const nx = center.x / length;
    const ny = center.y / length;
    const nz = center.z / length;
    const radius = Math.max((center.radius / center.count) * 1.05, 0.008);
    const upX = Math.abs(ny) < 0.99 ? 0 : 1;
    const upY = Math.abs(ny) < 0.99 ? 1 : 0;
    const upZ = 0;
    let tx = upY * nz - upZ * ny;
    let ty = upZ * nx - upX * nz;
    let tz = upX * ny - upY * nx;
    const tLength = Math.hypot(tx, ty, tz) || 1;
    tx /= tLength;
    ty /= tLength;
    tz /= tLength;
    const bx = ny * tz - nz * ty;
    const by = nz * tx - nx * tz;
    const bz = nx * ty - ny * tx;
    const base = positions.length / 3;
    positions.push(
      nx * (length + 0.003),
      ny * (length + 0.003),
      nz * (length + 0.003),
    );
    for (let k = 0; k < 6; k += 1) {
      const angle = (Math.PI / 3) * k;
      const cos = Math.cos(angle) * radius;
      const sin = Math.sin(angle) * radius;
      positions.push(
        nx * (length + 0.003) + tx * cos + bx * sin,
        ny * (length + 0.003) + ty * cos + by * sin,
        nz * (length + 0.003) + tz * cos + bz * sin,
      );
    }
    for (let k = 0; k < 6; k += 1) {
      indices.push(base, base + 1 + k, base + 1 + ((k + 1) % 6));
    }
  });
  if (centers.size < 10 || !positions.length) return null;
  return {
    position: new Float32Array(positions),
    indices: new Uint16Array(indices),
  };
}

function createPrimitive(json, binary, primitive, color, kind, drawMode, geometry) {
  if (!primitive.attributes?.POSITION) return null;
  if (drawMode !== gl.TRIANGLES && drawMode !== gl.LINE_STRIP) return null;
  const position = geometry?.position || readAccessor(
    json,
    binary,
    primitive.attributes.POSITION,
  );
  const buffer = gl.createBuffer();
  gl.bindBuffer(gl.ARRAY_BUFFER, buffer);
  gl.bufferData(gl.ARRAY_BUFFER, position, gl.STATIC_DRAW);

  let indexBuffer = null;
  let indexCount = 0;
  let indexType = 0;
  if (primitive.indices != null || geometry?.indices) {
    let indices = geometry?.indices || readAccessor(json, binary, primitive.indices);
    indexType = geometry?.indices
      ? gl.UNSIGNED_SHORT
      : accessorIndexType(json, primitive.indices);
    if (indexType === gl.UNSIGNED_INT) {
      if (!gl.getExtension("OES_element_index_uint")) {
        let maxIndex = 0;
        for (let i = 0; i < indices.length; i += 1) {
          if (indices[i] > maxIndex) maxIndex = indices[i];
        }
        if (maxIndex > 65535) {
          throw new Error("模型索引超出 WebGL1 上限");
        }
        indices = new Uint16Array(indices);
        indexType = gl.UNSIGNED_SHORT;
      }
    }
    indexBuffer = gl.createBuffer();
    gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, indexBuffer);
    gl.bufferData(gl.ELEMENT_ARRAY_BUFFER, indices, gl.STATIC_DRAW);
    indexCount = indices.length;
  }

  return {
    buffer,
    indexBuffer,
    indexCount,
    count: position.length / 3,
    type: indexType,
    mode: drawMode,
    color,
    kind,
  };
}

function materialIsLight(json, materialIndex) {
  const material = json.materials?.[materialIndex];
  const color = material?.pbrMetallicRoughness?.baseColorFactor;
  if (!color) return true;
  return color[0] > 0.85 && color[1] > 0.85 && color[2] > 0.85;
}

function collectPrimitives(json) {
  const transformedMeshes = new Set();
  (json.nodes || []).forEach((node) => {
    if (node.mesh == null) return;
    if (node.matrix || node.translation || node.rotation || node.scale) {
      // 带节点变换的是模型自带的彩色航线装饰，与站点视觉无关
      transformedMeshes.add(node.mesh);
    }
  });

  const candidates = [];
  json.meshes.forEach((mesh, index) => {
    if (transformedMeshes.has(index)) return;
    const primitive = mesh.primitives?.[0];
    if (!primitive?.attributes?.POSITION) return;
    candidates.push({ primitive, mode: primitive.mode ?? 4 });
  });

  let dotPrimitive = null;
  const gridPrimitives = [];
  const fallbackTriangles = [];
  const fallbackLines = [];

  candidates.forEach(({ primitive, mode }) => {
    const count = json.accessors[primitive.attributes.POSITION].count;
    if (count === 28600) {
      dotPrimitive = primitive;
    } else if (count === 73 || count === 33) {
      if (mode === 3) gridPrimitives.push(primitive);
    } else if (mode === 4) {
      fallbackTriangles.push({ primitive, count });
    } else if (mode === 3 && materialIsLight(json, primitive.material)) {
      fallbackLines.push(primitive);
    }
  });

  if (!dotPrimitive && fallbackTriangles.length) {
    // 模型换导出参数时顶点数会变，退化到“最大三角面网格即点阵”的兜底
    fallbackTriangles.sort((a, b) => b.count - a.count);
    dotPrimitive = fallbackTriangles[0].primitive;
  }
  if (!gridPrimitives.length) {
    gridPrimitives.push(...fallbackLines);
  }
  if (!dotPrimitive) {
    throw new Error("GLB 中未找到点阵网格");
  }
  return { dotPrimitive, gridPrimitives };
}

function parseGlb(buffer) {
  const view = new DataView(buffer);
  if (view.getUint32(0, true) !== GLB_MAGIC) {
    throw new Error("不是有效的 GLB 文件");
  }
  if (view.getUint32(4, true) !== 2) {
    throw new Error("仅支持 glTF 2.0");
  }
  let offset = 12;
  let json = null;
  let binary = null;
  while (offset + 8 <= buffer.byteLength) {
    const length = view.getUint32(offset, true);
    const type = view.getUint32(offset + 4, true);
    const start = offset + 8;
    if (type === CHUNK_JSON) {
      json = JSON.parse(
        new TextDecoder().decode(new Uint8Array(buffer, start, length)),
      );
    } else if (type === CHUNK_BIN) {
      binary = new Uint8Array(buffer, start, length);
    }
    offset = start + length;
  }
  if (!json || !binary) throw new Error("GLB 缺少 JSON/BIN 块");
  return { json, binary };
}

async function loadModel(signal) {
  const response = await fetch("/models/world-globe.glb", { signal });
  if (!response.ok) {
    throw new Error(`模型加载失败：${response.status}`);
  }
  return parseGlb(await response.arrayBuffer());
}

function loadPrimitives(json, binary, colors) {
  const { dotPrimitive, gridPrimitives } = collectPrimitives(json);
  const result = [];
  const brand = normalizeColor(colors.brand);
  const grid = normalizeColor(colors.grid);
  // 把模型自带的圆点重建成正六边形点阵，保持同一批落点
  const hexGeometry = buildHexDots(json, binary, dotPrimitive);
  const dots = createPrimitive(
    json,
    binary,
    dotPrimitive,
    brand,
    "dots",
    gl.TRIANGLES,
    hexGeometry,
  );
  if (dots) result.push(dots);
  gridPrimitives.forEach((primitive) => {
    const line = createPrimitive(
      json,
      binary,
      primitive,
      grid,
      "grid",
      gl.LINE_STRIP,
    );
    if (line) result.push(line);
  });
  return result;
}

/* ---------------- 标点 ---------------- */

function latLonToVector(lat, lon, radius) {
  const phi = lat * DEG;
  const theta = (lon + LON_OFFSET) * DEG;
  return [
    radius * Math.cos(phi) * Math.sin(theta),
    radius * Math.sin(phi),
    radius * Math.cos(phi) * Math.cos(theta),
  ];
}

function markerWorldZ(local) {
  const cy = Math.cos(spin);
  const sy = Math.sin(spin);
  const z = -local[0] * sy + local[2] * cy;
  const cx = Math.cos(tilt);
  const sx = Math.sin(tilt);
  return local[1] * sx + z * cx;
}

function buildMarkers() {
  markerPoints = props.markers
    .filter((item) => Number.isFinite(item.lat) && Number.isFinite(item.lon))
    .map((item) => latLonToVector(item.lat, item.lon, SPHERE_RADIUS + 0.045));
  if (!running) renderStatic();
}

function drawMarkers(mvp) {
  if (!markerCtx || !themeColors) return;
  const width = markerCanvas.width;
  const height = markerCanvas.height;
  if (!width || !height) return;
  markerCtx.clearRect(0, 0, width, height);
  if (!markerPoints.length) return;

  const dpr = Math.min(window.devicePixelRatio || 1, 2);
  const points = [];
  markerPoints.forEach((local) => {
    const worldZ = markerWorldZ(local);
    if (worldZ <= 0.02) return;
    const clipX =
      mvp[0] * local[0] +
      mvp[4] * local[1] +
      mvp[8] * local[2] +
      mvp[12];
    const clipY =
      mvp[1] * local[0] +
      mvp[5] * local[1] +
      mvp[9] * local[2] +
      mvp[13];
    const clipW =
      mvp[3] * local[0] +
      mvp[7] * local[1] +
      mvp[11] * local[2] +
      mvp[15];
    if (clipW <= 0) return;
    points.push({
      x: (clipX / clipW * 0.5 + 0.5) * width,
      y: (1 - (clipY / clipW * 0.5 + 0.5)) * height,
      alpha: Math.min(1, (worldZ - 0.02) / 0.18),
    });
  });

  // 襄阳/十堰/西安等在球面很近，屏幕空间轻量散开，避免叠成一个点
  const minDistance = 12 * dpr;
  for (let pass = 0; pass < 3; pass += 1) {
    for (let i = 0; i < points.length; i += 1) {
      for (let j = i + 1; j < points.length; j += 1) {
        let dx = points[j].x - points[i].x;
        let dy = points[j].y - points[i].y;
        let distance = Math.hypot(dx, dy);
        if (distance >= minDistance) continue;
        if (distance < 0.01) {
          dx = Math.cos((i + j) * 2.39996);
          dy = Math.sin((i + j) * 2.39996);
          distance = 1;
        }
        const push = (minDistance - Math.min(distance, minDistance)) / 2;
        const ux = (dx / distance) * push;
        const uy = (dy / distance) * push;
        points[i].x -= ux;
        points[i].y -= uy;
        points[j].x += ux;
        points[j].y += uy;
      }
    }
  }

  const [red, green, blue] = themeColors.marker;
  points.forEach((point) => {
    markerCtx.globalAlpha = point.alpha;
    markerCtx.beginPath();
    markerCtx.arc(point.x, point.y, 9 * dpr, 0, Math.PI * 2);
    markerCtx.fillStyle = `rgba(${red}, ${green}, ${blue}, 0.22)`;
    markerCtx.fill();
    markerCtx.beginPath();
    markerCtx.arc(point.x, point.y, 5.5 * dpr, 0, Math.PI * 2);
    markerCtx.fillStyle = "rgba(255, 255, 255, 0.96)";
    markerCtx.fill();
    markerCtx.beginPath();
    markerCtx.arc(point.x, point.y, 3.2 * dpr, 0, Math.PI * 2);
    markerCtx.fillStyle = `rgb(${red}, ${green}, ${blue})`;
    markerCtx.fill();
  });
  markerCtx.globalAlpha = 1;
}

/* ---------------- 渲染 ---------------- */

function resize() {
  if (!gl || !hostRef.value) return;
  const dpr = Math.min(window.devicePixelRatio || 1, 2);
  const width = hostRef.value.clientWidth;
  const height = hostRef.value.clientHeight;
  if (!width || !height) return;
  const pixelWidth = Math.round(width * dpr);
  const pixelHeight = Math.round(height * dpr);
  [canvas, markerCanvas].forEach((element) => {
    if (!element) return;
    if (element.width !== pixelWidth || element.height !== pixelHeight) {
      element.width = pixelWidth;
      element.height = pixelHeight;
    }
  });
  viewportWidth = width;
  viewportHeight = height;
  gl.viewport(0, 0, pixelWidth, pixelHeight);
}

function drawScene() {
  if (!gl) return;
  const mvp = buildMvp(viewportWidth / viewportHeight);
  gl.clearColor(0, 0, 0, 0);
  gl.clear(gl.COLOR_BUFFER_BIT | gl.DEPTH_BUFFER_BIT);
  gl.enable(gl.BLEND);
  gl.blendFunc(gl.SRC_ALPHA, gl.ONE_MINUS_SRC_ALPHA);
  // 点阵和网格按面朝方向裁剪，背面不绘制；标点由 2D 覆盖层单独处理
  gl.enable(gl.CULL_FACE);
  gl.cullFace(gl.BACK);
  gl.disable(gl.DEPTH_TEST);

  gl.useProgram(meshProgram);
  gl.uniformMatrix4fv(meshLocations.mvp, false, mvp);

  primitives.forEach((primitive) => {
    gl.bindBuffer(gl.ARRAY_BUFFER, primitive.buffer);
    gl.enableVertexAttribArray(meshLocations.position);
    gl.vertexAttribPointer(meshLocations.position, 3, gl.FLOAT, false, 0, 0);
    const [r, g, b] = primitive.color;
    const alpha = primitive.kind === "grid" ? 0.55 : 1;
    gl.uniform4f(meshLocations.color, r, g, b, alpha);
    if (primitive.mode === gl.LINE_STRIP) {
      gl.drawArrays(primitive.mode, 0, primitive.count);
    } else if (primitive.indexBuffer) {
      gl.bindBuffer(gl.ELEMENT_ARRAY_BUFFER, primitive.indexBuffer);
      gl.drawElements(
        primitive.mode,
        primitive.indexCount,
        primitive.type,
        0,
      );
    }
  });

  drawMarkers(mvp);
}

function renderStatic() {
  if (!gl || !viewportWidth) return;
  drawScene();
}

/* ---------------- 动画循环 ---------------- */

function renderFrame(now) {
  raf = null;
  if (!running) return;
  if (now - lastFrame < FRAME_MS) {
    raf = requestAnimationFrame(renderFrame);
    return;
  }
  const delta = Math.min(now - lastFrame, 100);
  lastFrame = now;

  let finished = false;
  if (autoSpin) {
    spin -= AUTO_SPIN_SPEED * delta;
    tilt += (DEFAULT_TILT - tilt) * 0.06;
  } else {
    spin += (spinTarget - spin) * 0.09;
    tilt += (tiltTarget - tilt) * 0.09;
    finished =
      Math.abs(spinTarget - spin) < 0.0015 &&
      Math.abs(tiltTarget - tilt) < 0.0015;
  }
  drawScene();
  if (finished) {
    running = false;
    return;
  }
  raf = requestAnimationFrame(renderFrame);
}

function start() {
  if (running || !gl) return;
  if (REDUCED_MOTION) {
    renderStatic();
    return;
  }
  running = true;
  lastFrame = 0;
  raf = requestAnimationFrame(renderFrame);
}

function stop() {
  running = false;
  if (raf) {
    cancelAnimationFrame(raf);
    raf = null;
  }
}

function syncRunning() {
  const shouldRun =
    visible && !hidden && !disposed && primitives.length > 0;
  if (shouldRun) start();
  else stop();
}

function applyFocus() {
  const focus = props.focus;
  if (focus && Number.isFinite(focus.lat) && Number.isFinite(focus.lon)) {
    autoSpin = false;
    tiltTarget = focus.lat * DEG;
    spinTarget = shortestAngle(
      spin,
      -((focus.lon + LON_OFFSET) * DEG),
    );
  } else {
    autoSpin = true;
    tiltTarget = DEFAULT_TILT;
  }
  if (REDUCED_MOTION) {
    if (autoSpin) {
      tilt = DEFAULT_TILT;
    } else {
      spin = spinTarget;
      tilt = tiltTarget;
    }
  }
}

function shortestAngle(from, to) {
  let delta = (to - from) % (Math.PI * 2);
  if (delta > Math.PI) delta -= Math.PI * 2;
  if (delta < -Math.PI) delta += Math.PI * 2;
  return from + delta;
}

function handleVisibility() {
  hidden = document.hidden;
  syncRunning();
}

function applyCanvasStyle(element, zIndex) {
  element.style.position = "absolute";
  element.style.inset = "0";
  element.style.width = "100%";
  element.style.height = "100%";
  element.style.display = "block";
  element.style.zIndex = String(zIndex);
  element.style.pointerEvents = "none";
}

function clearLoadTimer() {
  if (loadTimer) {
    clearTimeout(loadTimer);
    loadTimer = null;
  }
}

function failLoad() {
  if (disposed || loadFailed) return;
  loadFailed = true;
  clearLoadTimer();
  emit("fail");
}

onMounted(async () => {
  if (typeof window === "undefined" || !hostRef.value) return;
  try {
    canvas = document.createElement("canvas");
    applyCanvasStyle(canvas, 1);
    hostRef.value.appendChild(canvas);
    gl = canvas.getContext("webgl", {
      antialias: true,
      alpha: true,
      powerPreference: "low-power",
    });
    if (!gl) throw new Error("WebGL unavailable");

    markerCanvas = document.createElement("canvas");
    markerCanvas.className = "world-globe-markers";
    markerCanvas.setAttribute("aria-hidden", "true");
    applyCanvasStyle(markerCanvas, 2);
    hostRef.value.appendChild(markerCanvas);
    markerCtx = markerCanvas.getContext("2d");
    themeColors = readThemeColors();

    setupPrograms();
    loadAbort = new AbortController();
    loadTimer = window.setTimeout(() => {
      failLoad();
      loadAbort?.abort();
    }, LOAD_TIMEOUT_MS);
    const { json, binary } = await loadModel(loadAbort.signal);
    clearLoadTimer();
    if (disposed) return;
    primitives = loadPrimitives(json, binary, themeColors);
    if (!primitives.some((primitive) => primitive.kind === "dots")) {
      throw new Error("模型点阵为空");
    }

    resize();
    buildMarkers();

    resizeObserver = new ResizeObserver(() => {
      resize();
      if (!running) renderStatic();
    });
    resizeObserver.observe(hostRef.value);

    document.addEventListener("visibilitychange", handleVisibility);

    if (typeof IntersectionObserver === "function") {
      stageObserver = new IntersectionObserver(
        (entries) => {
          visible = Boolean(entries[0]?.isIntersecting);
          syncRunning();
        },
        { threshold: 0.2 },
      );
      stageObserver.observe(hostRef.value);
    } else {
      visible = true;
    }

    emit("ready");
    syncRunning();
    if (!running) renderStatic();
  } catch {
    failLoad();
  }
});

onBeforeUnmount(() => {
  disposed = true;
  stop();
  loadAbort?.abort();
  loadAbort = null;
  clearLoadTimer();
  stageObserver?.disconnect();
  stageObserver = null;
  resizeObserver?.disconnect();
  resizeObserver = null;
  document.removeEventListener("visibilitychange", handleVisibility);
  if (gl) {
    primitives.forEach((primitive) => {
      gl.deleteBuffer(primitive.buffer);
      if (primitive.indexBuffer) gl.deleteBuffer(primitive.indexBuffer);
    });
    gl.deleteProgram(meshProgram);
    gl.getExtension("WEBGL_lose_context")?.loseContext();
  }
  canvas?.remove();
  markerCanvas?.remove();
  gl = null;
  canvas = null;
  markerCanvas = null;
  markerCtx = null;
  primitives = [];
});

watch(
  () => props.markers,
  () => buildMarkers(),
  { deep: true },
);

watch(
  () => props.focus,
  () => {
    applyFocus();
    if (REDUCED_MOTION) {
      renderStatic();
    } else if (visible && !hidden) {
      start();
    } else if (!running) {
      renderStatic();
    }
  },
  { deep: true },
);
</script>

<style scoped>
.world-globe-3d {
  position: absolute;
  inset: 0;
  z-index: 1;
  width: 100%;
  height: 100%;
}

.world-globe-3d :deep(canvas) {
  position: absolute;
  inset: 0;
  display: block;
  width: 100%;
  height: 100%;
}

.world-globe-3d :deep(canvas:first-child) {
  z-index: 1;
}

.world-globe-3d :deep(canvas.world-globe-markers) {
  z-index: 2;
  pointer-events: none;
}
</style>
