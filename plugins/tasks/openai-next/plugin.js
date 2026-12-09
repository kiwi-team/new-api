export const meta = {
  apiVersion: 1, key: "openai-next", name: "OpenAI Next", icon: "text:ON", version: "1.1.0",
  author: { name: "QuantumNous" },
  description: { en: "MAGI-2 video generation with text, frame guidance or media references", zh: "MAGI-2 文生视频、首尾帧引导和多模态参考视频生成" },
  baseUrl: "https://us.api.openai-next.com", models: ["magi-2"], fetchMode: "per_task",
  protocols: ["openai_video"], requiredCapabilities: ["s3-video@1"],
  usageSchema: { seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } } },
  usageExamples: [{ label: "1080p · 5s", facts: { seconds: 5 } }],
};

const ratios = {
  "2520x1080": "21:9", "2560x1080": "21:9", "1920x1080": "16:9", "1440x1080": "4:3",
  "1080x1080": "1:1", "1080x1440": "3:4", "1080x1920": "9:16",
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

function generationRequest(input) {
  if (input.metadata !== undefined && (!input.metadata || typeof input.metadata !== "object" || Array.isArray(input.metadata)))
    throw new Error("metadata must be an object");
  const req = { ...input.metadata, ...input };
  if (req.parts !== undefined) throw new Error("Use prompt and references to specify generation inputs");
  if (req.n !== undefined && req.n !== 1 && req.n !== "1") throw new Error("Only one video per generation is supported");
  const duration = seconds(req.seconds ?? req.duration ?? 5);
  if (req.duration !== undefined && seconds(req.duration) !== duration) throw new Error("seconds and duration must match");
  let aspectRatio = req.aspect_ratio ?? "16:9";
  if (req.size !== undefined && req.size !== "1080p") {
    const size = typeof req.size === "string" ? req.size.toLowerCase().replace("*", "x") : "";
    if (!Object.hasOwn(ratios, size)) throw new Error("Unsupported 1080p video size");
    if (req.aspect_ratio !== undefined && req.aspect_ratio !== ratios[size]) throw new Error("size and aspect_ratio must match");
    aspectRatio = ratios[size];
  }
  if (!Object.values(ratios).includes(aspectRatio)) throw new Error("Unsupported aspect_ratio");
  if (req.resolution !== undefined && req.resolution !== "1080p") throw new Error("MAGI-2 requires 1080p");
  if (req.generate_audio !== undefined && typeof req.generate_audio !== "boolean") throw new Error("generate_audio must be a boolean");
  const { action, parts } = generationParts(req);
  const body = { model: "magi-2", parts, duration, aspectRatio, resolution: "1080p", generateAudio: req.generate_audio ?? true };
  if (req.seed !== undefined) {
    if (!Number.isSafeInteger(req.seed) || req.seed < -1) throw new Error("seed must be an integer of -1 or greater");
    body.seed = req.seed;
  }

  return { action, body };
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
          req[name] = ["metadata", "images", "references", "generate_audio"].includes(name) ? JSON.parse(values[0]) : values[0];
        }
      } else if (ctx.body?.kind !== "json" || !req || typeof req !== "object" || Array.isArray(req)) throw new Error("JSON or multipart object required");
      for (const name of ["seed", "image_url", "end_image_url", "image_urls", "video_urls", "audio_urls"])
        if (Object.hasOwn(req, name)) throw new Error("Use metadata." + name + " for this parameter");
      const { action } = generationRequest(req);
      return { kind: "submit", model: ctx.model, action, requestBody: req };
    },
    render(ctx, task) {
      if (task.status === "SUCCESS") return { url: task.data.url };
      if (task.status === "FAILURE") return { error: { code: "task_failed", message: task.fail_reason } };
      return {};
    },
  },
};

function generationsURL(ctx) {
  if (!ctx.baseUrl.startsWith("https://")) throw new Error("OpenAI Next requires an HTTPS base URL");
  return ctx.baseUrl.replace(/\/+$/, "") + "/miga/v2/generations";
}

export function buildSubmitRequest(ctx) {
  if ((ctx.upstreamModel || ctx.model).toLowerCase() !== "magi-2") throw new Error("Unsupported OpenAI Next model");
  if (ctx.files?.length) throw new Error("OpenAI Next requires public HTTPS media URLs");
  const { action, body } = generationRequest(ctx.requestBody);
  return { url: generationsURL(ctx), method: "POST",
    headers: { Authorization: "Bearer " + ctx.apiKey, "Content-Type": "application/json" }, body,
    action, state: { seconds: body.duration }, nonIdempotent: true };
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  return { seconds: ctx.state?.seconds ?? generationRequest(ctx.requestBody).body.duration };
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
