const MUSE = "muse-video-2.0";

export const meta = {
  apiVersion: 1, key: "openai-next", name: "OpenAI Next", icon: "text:ON", version: "1.2.1",
  author: { name: "QuantumNous" },
  description: { en: "MAGI-2 and Muse Video 2.0 text and reference videos, plus MAGI-2 keyframes", zh: "MAGI-2 和 Muse Video 2.0 文生视频与参考生视频，支持 MAGI-2 首尾帧" },
  baseUrl: "https://us.api.openai-next.com", models: ["magi-2", MUSE], fetchMode: "per_task",
  protocols: ["openai_video"], requiredCapabilities: ["s3-video@1"], videoUrlFallbackModels: [MUSE],
  usageSchema: { seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } } },
  usageExamples: [{ label: "5s", facts: { seconds: 5 } }],
};

const ratios = {
  "2520x1080": "21:9", "2560x1080": "21:9", "1920x1080": "16:9", "1440x1080": "4:3",
  "1080x1080": "1:1", "1080x1440": "3:4", "1080x1920": "9:16",
};
const museRatios = {
  ...ratios, "1680x720": "21:9", "1280x720": "16:9", "960x720": "4:3",
  "720x720": "1:1", "720x960": "3:4", "720x1280": "9:16",
};
const limits = { image: 10, video: 5, audio: 5 };
const referenceTypes = {
  first_frame: "image", last_frame: "image",
  reference_image: "image", reference_video: "video", reference_audio: "audio",
};

function mediaURL(value) {
  if (typeof value !== "string" || value.length > 8192 || !/^https:\/\/[^\s/?#@\\]+(?:[/?][^\s#\\]*)?$/i.test(value.trim()))
    throw new Error("Expected a public HTTPS media URL");
  return value.trim();
}

function seconds(value) {
  const n = typeof value === "string" && /^\d+$/.test(value) ? Number(value) : value;
  if (!Number.isInteger(n) || n < 4 || n > 30) throw new Error("duration must be an integer from 4 to 30 seconds");
  return n;
}

function upstreamModel(ctx) {
  return (ctx.upstreamModel || ctx.model).toLowerCase();
}

function generationRequest(ctx, input = ctx.requestBody) {
  const model = upstreamModel(ctx);
  if (!meta.models.includes(model)) throw new Error("Unsupported OpenAI Next model");
  const muse = model === MUSE;
  if (input.metadata !== undefined && (!input.metadata || typeof input.metadata !== "object" || Array.isArray(input.metadata)))
    throw new Error("metadata must be an object");
  const req = { ...input.metadata, ...input };
  if (req.parts !== undefined) throw new Error("Use prompt and references to specify generation inputs");
  if (req.n !== undefined && req.n !== 1 && req.n !== "1") throw new Error("Only one video per generation is supported");
  if (muse && (req.seconds === null || req.aspect_ratio === null)) throw new Error("seconds and aspect_ratio cannot be null");
  const duration = seconds(req.seconds ?? req.duration ?? (muse ? 4 : 5));
  if (req.duration !== undefined && seconds(req.duration) !== duration) throw new Error("seconds and duration must match");
  let aspectRatio = req.aspect_ratio ?? "16:9";
  const sizes = muse ? museRatios : ratios;
  if (req.size !== undefined && req.size !== (muse ? "720p" : "1080p")) {
    const size = typeof req.size === "string" ? req.size.toLowerCase().replace("*", "x") : "";
    if (!Object.hasOwn(sizes, size)) throw new Error("Unsupported video size");
    if (req.aspect_ratio !== undefined && req.aspect_ratio !== sizes[size]) throw new Error("size and aspect_ratio must match");
    aspectRatio = sizes[size];
  }
  if (!Object.values(sizes).includes(aspectRatio)) throw new Error("Unsupported aspect_ratio");
  if (muse) {
    if (typeof req.prompt !== "string" || !req.prompt.trim()) throw new Error("Muse requires a nonempty prompt");
    const body = { model, prompt: req.prompt, seconds: duration, aspect_ratio: aspectRatio };
    if (req.mute_voice !== undefined) {
      if (typeof req.mute_voice !== "boolean") throw new Error("mute_voice must be a boolean");
      body.mute_voice = req.mute_voice;
    }
    const images = museReferenceImages(req);
    const action = images.length ? "reference_to_video" : "text_to_video";
    if (req.mode !== undefined && req.mode !== action && req.mode !== action.replace(/_/g, "-"))
      throw new Error("Muse mode must match the presence of reference_images");
    if (images.length) body.reference_images = images;
    return { action, body, duration };
  }
  if (req.resolution !== undefined && req.resolution !== "1080p") throw new Error("MAGI-2 requires 1080p");
  if (req.generate_audio !== undefined && typeof req.generate_audio !== "boolean") throw new Error("generate_audio must be a boolean");
  const { action, parts } = generationParts(req);
  const body = { model, parts, duration, aspectRatio, resolution: "1080p", generateAudio: req.generate_audio ?? true };
  if (req.seed !== undefined) {
    if (!Number.isSafeInteger(req.seed) || req.seed < -1) throw new Error("seed must be an integer of -1 or greater");
    body.seed = req.seed;
  }

  return { action, body, duration };
}

// Muse assigns @Image1, @Image2, ... by position, including for a single image.
function museReferenceImages(req) {
  for (const field of ["first_frame", "last_frame", "last_frame_uri", "end_image_url", "video_url", "video_urls", "audio_urls", "reference_videos", "reference_audios"]) {
    if (req[field] !== undefined) throw new Error("Muse supports reference images only");
  }
  const sources = ["reference_images", "reference_image", "references", "images", "input_reference", "image", "image_urls", "image_url"]
    .filter(field => req[field] !== undefined);
  if (!sources.length) return [];
  if (sources.length > 1) throw new Error("Use only one reference image field");
  const field = sources[0];
  const images = ["input_reference", "image", "image_url", "reference_image"].includes(field) ? [req[field]] : req[field];
  if (!Array.isArray(images) || images.length < 1 || images.length > 4) throw new Error("Muse requires 1 to 4 reference images");
  return images.map(image => {
    if (field === "references") {
      if (!image || (image.type !== undefined && image.type !== "image") || (image.role !== undefined && image.role !== "reference_image"))
        throw new Error("Muse references must be images with the reference_image role");
      image = image.url;
    }
    if (typeof image === "string" && /^data:image\/[a-z0-9.+-]+;base64,[A-Za-z0-9+/]+={0,2}$/i.test(image)) return image;
    return mediaURL(image);
  });
}

function generationParts(req) {
  const refs = req.references ?? [];
  const images = req.images ?? [];
  if (!Array.isArray(refs) || !Array.isArray(images)) throw new Error("references and images must be arrays");
  if (refs.length > 20 || images.length > limits.image) throw new Error("Too many media references");
  const media = [...refs];
  if (!refs.length && images.length > 2) {
    for (const url of images) media.push({ type: "image", url });
  }
  for (const type of Object.keys(limits)) {
    const urls = req[type + "_urls"];
    if (urls === undefined) continue;
    if (refs.length || images.length || !Array.isArray(urls) || urls.length > limits[type]) throw new Error("Invalid or conflicting reference URL lists");
    for (const url of urls) media.push({ type, url });
  }
  if (media.length > 20) throw new Error("Too many media references");
  const counts = { image: 0, video: 0, audio: 0 };
  const frames = {};
  const imageURLs = [];
  const parts = [];
  for (const ref of media) {
    if (!ref || typeof ref !== "object" || Array.isArray(ref) || (ref.role !== undefined && typeof ref.role !== "string"))
      throw new Error("Invalid media reference");
    const role = ref.role ?? ("reference_" + (ref.type ?? "image"));
    if (!Object.hasOwn(referenceTypes, role) || (ref.type !== undefined && ref.type !== referenceTypes[role]))
      throw new Error("Invalid reference type or role");
    const type = referenceTypes[role];
    const url = mediaURL(ref.url);
    if (type === "image") imageURLs.push(url);
    if (role === "first_frame" || role === "last_frame") {
      if (frames[role]) throw new Error("Only one " + role + " is supported");
      frames[role] = url;
      continue;
    }
    if (++counts[type] > limits[type]) throw new Error("Too many reference_" + type + " items");
    parts.push({ type: role, [type]: { url } });
  }

  // The legacy gateway decoder mirrors explicit image references in image/images.
  if (refs.length) {
    if (req.image !== undefined && mediaURL(req.image) !== imageURLs[0]) throw new Error("Conflicting references and image");
    if (images.length && (images.length !== imageURLs.length || images.some((url, i) => mediaURL(url) !== imageURLs[i])))
      throw new Error("Conflicting references and images");
  }
  const frameImages = !refs.length && images.length <= 2 ? images : [];
  const aliases = {
    first_frame: [req.input_reference, req.image_url, refs.length ? undefined : req.image, frameImages[0]],
    last_frame: [req.last_frame_uri, req.end_image_url, frameImages[1]],
  };
  for (const [role, values] of Object.entries(aliases)) {
    for (const value of values) {
      if (value === undefined) continue;
      const url = mediaURL(value);
      if (frames[role] && frames[role] !== url) throw new Error("Conflicting " + role + " URLs");
      frames[role] = url;
    }
  }
  if (frames.last_frame && !frames.first_frame) throw new Error("A last frame requires a first frame");
  if (req.prompt !== undefined && typeof req.prompt !== "string") throw new Error("prompt must be a string");
  let prompt = req.prompt ?? "";
  const action = frames.first_frame ? "image_to_video" : parts.length ? "reference_to_video" : "text_to_video";
  if (frames.first_frame) {
    if (parts.length) throw new Error("Keyframes and reference media cannot be combined");
    // OpenAI Next accepts reference images and one text part. Bind frame roles in that text.
    let guidance = "Use the first reference image as the first frame of the video.";
    parts.push({ type: "reference_image", image: { url: frames.first_frame } });
    if (frames.last_frame) {
      guidance += " Use the second reference image as the last frame of the video.";
      parts.push({ type: "reference_image", image: { url: frames.last_frame } });
    }
    prompt = prompt.trim() ? guidance + "\n\n" + prompt : guidance;
  }
  if (!prompt.trim() || prompt.length > 30000 || Array.from(prompt).length > 15000)
    throw new Error("A nonempty prompt of up to 15000 characters including any frame guidance is required");
  parts.unshift({ type: "text", text: prompt });
  return { action, parts };
}

export const protocols = {
  openai_video: {
    decodeRequest(ctx) {
      let req = ctx.body?.value;
      if (ctx.body?.kind === "multipart") {
        if (ctx.body.files?.length) throw new Error("OpenAI Next requires public HTTPS media URLs");
        req = Object.create(null);
        for (const [name, values] of Object.entries(ctx.body.fields || {})) {
          if (values.length !== 1) throw new Error(name + " must be provided once");
          req[name] = ["metadata", "images", "references", "generate_audio", "reference_images", "mute_voice"].includes(name) ? JSON.parse(values[0]) : values[0];
        }
      } else if (ctx.body?.kind !== "json" || !req || typeof req !== "object" || Array.isArray(req)) throw new Error("JSON or multipart object required");
      for (const name of ["seed", "image_url", "end_image_url", "image_urls", "video_urls", "audio_urls"])
        if (Object.hasOwn(req, name)) throw new Error("Use metadata." + name + " for this parameter");
      const { action } = generationRequest(ctx, req);
      return { kind: "submit", model: ctx.model, action, requestBody: req };
    },
    render(ctx, task) {
      if (task.status === "SUCCESS") return { url: task.data.url, video_url: task.data.url };
      if (task.status === "FAILURE") return { error: { code: "task_failed", message: task.fail_reason } };
      return {};
    },
  },
};

function generationsURL(ctx) {
  if (!ctx.baseUrl.startsWith("https://")) throw new Error("OpenAI Next requires an HTTPS base URL");
  return ctx.baseUrl.replace(/\/+$/, "") + (upstreamModel(ctx) === MUSE ? "/v1/videos" : "/miga/v2/generations");
}

export function buildSubmitRequest(ctx) {
  if (ctx.files?.length) throw new Error("OpenAI Next requires public HTTPS media URLs");
  const { action, body, duration } = generationRequest(ctx);
  return { url: generationsURL(ctx), method: "POST",
    headers: { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json" }, body,
    action, state: { seconds: duration }, nonIdempotent: true };
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  return { seconds: ctx.state?.seconds ?? generationRequest(ctx).duration };
}

export function parseSubmitResponse(ctx, response) {
  const id = response.body?.id;
  if (typeof id !== "string" || !id.trim()) throw new Error("OpenAI Next did not return a task ID");
  return { taskId: id, taskData: { id } };
}

export function buildQueryRequest(ctx) {
  return { url: generationsURL(ctx) + "/" + encodeURIComponent(ctx.taskId), method: "GET", headers: { Authorization: "Bearer " + ctx.apiKey } };
}

export function parseTaskResult(ctx, data) {
  if (data?.id !== ctx.taskId) return { status: "UNKNOWN", reason: "Unexpected OpenAI Next task ID" };
  if (upstreamModel(ctx) === MUSE) {
    switch (data.status) {
      case "queued": return { status: "QUEUED", progress: "0%" };
      case "in_progress":
      case "processing": {
        const result = { status: "IN_PROGRESS" };
        if (Number.isInteger(data.progress) && data.progress >= 0 && data.progress < 100) result.progress = data.progress + "%";
        return result;
      }
      case "completed": return { status: "SUCCESS", url: mediaURL(data.video_url) };
      case "failed":
      case "cancelled":
      case "canceled":
      case "expired": return { status: "FAILURE", reason: data.error?.message || "Muse task " + data.status };
      default: return { status: "UNKNOWN", reason: "Unrecognized Muse task status" };
    }
  }
  switch (data.status) {
    case "queued": return { status: "QUEUED" };
    case "processing": return { status: "IN_PROGRESS" };
    case "succeeded": return { status: "SUCCESS", url: mediaURL(data.output?.videoUrl) };
    case "failed":
    case "canceled": return { status: "FAILURE", reason: data.error?.message || "OpenAI Next task " + data.status };
    default: return { status: "UNKNOWN", reason: "Unrecognized OpenAI Next task status" };
  }
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" && task.data?.url ? [{ key: "video", type: "video", mimeType: "video/mp4" }] : [];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video" || ctx.status !== "SUCCESS" || !ctx.data?.url) throw new Error("artifact_not_found");
  return { method: ctx.clientRequest.method, url: ctx.data.url, credentialless: true };
}
