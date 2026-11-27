export const meta = {
  apiVersion: 1,
  key: "higgsfield",
  name: "Higgsfield",
  icon: "text:HF",
  version: "1.0.0",
  author: { name: "QuantumNous" },
  description: { en: "MAGI-2 video generation from text, keyframes and media references", zh: "MAGI-2 文生视频、首尾帧和多模态参考视频生成" },
  baseUrl: "https://api.higgsfield.ai",
  models: ["magi-2"],
  fetchMode: "per_task",
  protocols: ["openai_video", { name: "openai_responses", supports: ["stream", "sync", "background"] }],
  usageSchema: {
    seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } },
  },
  usageExamples: [{ label: "1080p · 5s", facts: { seconds: 5 } }],
};

const sizeRatios = {
  "2520x1080": "21:9", "2560x1080": "21:9", "1920x1080": "16:9", "1440x1080": "4:3",
  "1080x1080": "1:1", "1080x1440": "3:4", "1080x1920": "9:16",
};
const referenceLimits = { image_urls: 10, video_urls: 5, audio_urls: 5 };
const referenceRoles = {
  first_frame: { type: "image", field: "image_url" },
  last_frame: { type: "image", field: "end_image_url" },
  reference_image: { type: "image", field: "image_urls" },
  reference_video: { type: "video", field: "video_urls" },
  reference_audio: { type: "audio", field: "audio_urls" },
};

function isObject(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function integer(value, name, min, max) {
  const n = typeof value === "string" && /^\d+$/.test(value) ? Number(value) : value;
  if (!Number.isInteger(n) || n < min || n > max) throw new Error(name + " must be an integer between " + min + " and " + max);
  return n;
}

function mediaURL(value, field) {
  const url = typeof value === "string" ? value.trim() : "";
  if (!/^https:\/\/[^\s/?#@\\]+(?:[/?#][^\s\\]*)?$/i.test(url) || url.length > 8192)
    throw new Error(field + " must be a public HTTPS URL");
  return url;
}

function videoMedia(req) {
  const media = {};
  for (const field of Object.keys(referenceLimits)) {
    if (req[field] === undefined) continue;
    if (!Array.isArray(req[field]) || req[field].length > referenceLimits[field]) throw new Error("Invalid " + field + " list");
    if (req[field].length) media[field] = req[field].map(url => mediaURL(url, field));
  }
  if (req.references !== undefined && !Array.isArray(req.references)) throw new Error("references must be an array");
  if (req.images !== undefined && !Array.isArray(req.images)) throw new Error("images must be an array");
  const refs = req.references || [];
  const images = req.images || [];
  if (refs.length) {
    if (Object.keys(media).length) throw new Error("Use either references or the media URL lists");
    const refImages = [];
    for (const ref of refs) {
      if (!isObject(ref)) throw new Error("Each reference must be an object");
      const role = ref.role ?? ("reference_" + (ref.type ?? "image"));
      if (typeof role !== "string" || !Object.hasOwn(referenceRoles, role)) throw new Error("Unsupported MAGI-2 reference role");
      const { type, field } = referenceRoles[role];
      if (ref.type !== undefined && ref.type !== type) throw new Error("Unsupported MAGI-2 reference type for " + role);
      const url = mediaURL(ref.url, role);
      if (type === "image") refImages.push(url);
      if (referenceLimits[field]) {
        if (!media[field]) media[field] = [];
        if (media[field].length >= referenceLimits[field]) throw new Error("Too many " + role + " references");
        media[field].push(url);
      } else {
        if (media[field]) throw new Error("Only one " + role + " is supported");
        media[field] = url;
      }
    }
    // The legacy task decoder also exposes the same reference URLs as image/images.
    if ((images.length && (images.length !== refImages.length || images.some((url, i) => url !== refImages[i]))) ||
        (req.image !== undefined && req.image !== refImages[0])) throw new Error("Conflicting references and images");
  } else if (images.length > 2) {
    if (media.image_urls || images.length > referenceLimits.image_urls) throw new Error("Invalid or conflicting reference images");
    media.image_urls = images.map(url => mediaURL(url, "images"));
  }
  const frames = {
    image_url: [req.input_reference, refs.length ? undefined : req.image, req.image_url],
    end_image_url: [req.last_frame_uri, req.end_image_url],
  };
  if (!refs.length && images.length <= 2) {
    frames.image_url.push(images[0]);
    frames.end_image_url.push(images[1]);
  }
  for (const field of Object.keys(frames)) {
    for (const value of frames[field]) {
      if (value === undefined) continue;
      const url = mediaURL(value, field);
      if (media[field] && media[field] !== url) throw new Error("Conflicting " + field);
      media[field] = url;
    }
  }
  if (media.end_image_url && !media.image_url) throw new Error("A last frame requires a first frame");
  if (media.image_url && (media.image_urls || media.video_urls || media.audio_urls)) throw new Error("Keyframes and reference media cannot be combined");
  return media;
}

function magiRequest(request) {
  if (request.metadata !== undefined && !isObject(request.metadata)) throw new Error("metadata must be an object");
  const req = { ...request.metadata, ...request };
  const body = videoMedia(req);
  const action = body.image_url ? "image_to_video" : Object.keys(body).length ? "reference_to_video" : "text_to_video";
  if (req.prompt !== undefined) {
    if (typeof req.prompt !== "string" || req.prompt.length > 30000 || Array.from(req.prompt).length > 15000)
      throw new Error("prompt must be a string of up to 15000 characters");
    if (req.prompt.trim()) body.prompt = req.prompt;
  }
  if (action === "text_to_video" && !body.prompt) throw new Error("prompt is required for text-to-video");
  if (req.n !== undefined) integer(req.n, "n", 1, 1);
  body.duration = req.duration === undefined ? 5 : integer(req.duration, "duration", 4, 30);
  if (req.seconds !== undefined) {
    const seconds = integer(req.seconds, "seconds", 4, 30);
    if (req.duration !== undefined && seconds !== body.duration) throw new Error("seconds and duration must match");
    body.duration = seconds;
  }
  if (req.seed !== undefined) body.seed = integer(req.seed, "seed", 0, 4294967295);
  if (req.generate_audio !== undefined && typeof req.generate_audio !== "boolean") throw new Error("generate_audio must be a boolean");
  body.generate_audio = req.generate_audio === undefined ? true : req.generate_audio;
  if (req.resolution !== undefined && (typeof req.resolution !== "string" || req.resolution.toLowerCase() !== "1080p"))
    throw new Error("MAGI-2 supports 1080p resolution");
  body.resolution = "1080p";
  let ratio = req.aspect_ratio;
  if (req.size !== undefined && typeof req.size !== "string") throw new Error("size must be a string");
  if (req.size !== undefined && req.size.toLowerCase() !== "1080p") {
    const size = req.size.toLowerCase().replace("*", "x");
    if (!Object.hasOwn(sizeRatios, size)) throw new Error("Unsupported 1080p video size");
    if (ratio !== undefined && ratio !== sizeRatios[size]) throw new Error("size and aspect_ratio must match");
    ratio = sizeRatios[size];
  }
  if (ratio !== undefined && !Object.values(sizeRatios).includes(ratio)) throw new Error("Unsupported aspect_ratio");
  body.aspect_ratio = ratio === undefined ? "16:9" : ratio;
  return { action: action, requestBody: body };
}

function upstreamRequest(ctx, path, body) {
  const base = ctx.baseUrl.replace(/\/+$/, "");
  if (!base.startsWith("https://")) throw new Error("Higgsfield requires an HTTPS base URL");
  if (typeof ctx.apiKey !== "string" || !/^[^:\s]+:[^:\s]+$/.test(ctx.apiKey)) throw new Error("Higgsfield credentials must use KEY_ID:KEY_SECRET");
  const headers = { Authorization: "Key " + ctx.apiKey, Accept: "application/json" };
  if (!body) return { method: "GET", url: base + path, headers: headers };
  headers["Content-Type"] = "application/json";
  return { method: "POST", url: base + path, headers: headers, body: body };
}

export function buildSubmitRequest(ctx) {
  if ((ctx.upstreamModel || ctx.model).toLowerCase() !== "magi-2") throw new Error("Unsupported Higgsfield model");
  if ((ctx.files || []).length) throw new Error("MAGI-2 requires public HTTPS media URLs");
  const request = magiRequest(ctx.requestBody);
  const path = "/sand/magi-2/" + request.action.replace(/_/g, "-");
  const descriptor = upstreamRequest(ctx, path, request.requestBody);
  if (ctx.publicTaskId) descriptor.headers["Idempotency-Key"] = ctx.publicTaskId;
  descriptor.action = request.action;
  descriptor.state = { seconds: request.requestBody.duration };
  return descriptor;
}

export function extractUsage(ctx) {
  if (ctx.usagePurpose === "billing_ratios") return null;
  return { seconds: ctx.state?.seconds ?? magiRequest(ctx.requestBody).requestBody.duration };
}

export function extractUsageOnComplete() {
  // All three modes bill the requested seconds, including when audio is enabled.
  return null;
}

export function parseSubmitResponse(ctx, response) {
  const data = response.body;
  if (!data || typeof data.request_id !== "string" || !data.request_id.trim()) throw new Error("Higgsfield did not return a request_id");
  return { taskId: data.request_id, taskData: data };
}

export function buildQueryRequest(ctx) {
  return upstreamRequest(ctx, "/requests/" + encodeURIComponent(ctx.taskId) + "/status");
}

export function parseTaskResult(ctx, data) {
  switch (data && data.status) {
    case "queued": return { status: "QUEUED" };
    case "in_progress": return { status: "IN_PROGRESS" };
    case "completed":
      if (!data.video || !data.video.url) return { status: "UNKNOWN", reason: "Completed MAGI-2 task has no video URL" };
      return { status: "SUCCESS", progress: "100%", url: mediaURL(data.video.url, "video.url") };
    case "failed":
    case "nsfw":
    case "canceled":
      const error = data.error;
      const reason = typeof error === "string" ? error : error && error.message;
      return { status: "FAILURE", reason: reason || "Higgsfield task " + data.status };
    default: return { status: "UNKNOWN", reason: "Unrecognized Higgsfield task status" };
  }
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" && task.data?.video?.url ? [{ key: "video", type: "video", mimeType: "video/mp4" }] : [];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video" || !ctx.data?.video?.url) throw new Error("artifact_not_found");
  return { method: ctx.clientRequest.method, url: mediaURL(ctx.data.video.url, "video.url"), credentialless: true };
}

function responsesVideoText(ctx) {
  const url = ctx.artifacts?.video?.url;
  if (!url) throw new Error("video artifact is unavailable");
  return '<video controls src="' + url.replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;") + '"></video>';
}

export const protocols = {
  openai_video: {
    decodeRequest(ctx) {
      let req;
      if (ctx.body?.kind === "multipart") {
        if ((ctx.body.files || []).length) throw new Error("MAGI-2 requires public HTTPS media URLs");
        req = Object.create(null);
        for (const [name, values] of Object.entries(ctx.body.fields || {})) {
          if (values.length !== 1) throw new Error(name + " must be provided once");
          req[name] = values[0];
          if (["metadata", "references", "images", "generate_audio"].includes(name)) {
            try { req[name] = JSON.parse(values[0]); } catch (_) { throw new Error(name + " must be valid JSON"); }
          }
        }
      } else if (ctx.body?.kind === "json" && isObject(ctx.body.value)) req = ctx.body.value;
      else throw new Error("JSON or multipart object required");
      for (const name of ["seed", "image_url", "end_image_url", ...Object.keys(referenceLimits)]) {
        if (Object.hasOwn(req, name)) throw new Error("Use metadata." + name + " for this Higgsfield parameter");
      }
      return { kind: "submit", model: ctx.model, ...magiRequest(req) };
    },
    render(ctx, task) {
      if (task.status === "SUCCESS") return { url: task.data.video.url };
      if (task.status === "FAILURE") return { error: { code: "task_failed", message: task.fail_reason } };
      return {};
    },
  },
  openai_responses: {
    decodeRequest(ctx) {
      if (ctx.body?.kind !== "json" || !isObject(ctx.body.value)) throw new Error("JSON object required");
      const req = { ...ctx.body.value };
      if (typeof req.input === "string") req.prompt = req.input;
      else if (req.input !== undefined) {
        if (!Array.isArray(req.input)) throw new Error("input must be a string or array");
        const texts = [], images = [];
        for (const item of req.input) {
          const content = item?.content ?? item;
          for (const part of Array.isArray(content) ? content : [content]) {
            if (typeof part === "string") texts.push(part);
            else if (["text", "input_text"].includes(part?.type) && typeof part.text === "string") texts.push(part.text);
            else if (["image_url", "input_image"].includes(part?.type)) images.push(part.image_url?.url ?? part.image_url);
            else throw new Error("Unsupported MAGI-2 Responses input");
          }
        }
        if (texts.length) req.prompt = texts.join("\n");
        if (images.length) {
          if (req.images !== undefined) throw new Error("Provide images in either input or images");
          req.images = images;
        }
      }
      return { kind: "submit", model: ctx.model, ...magiRequest(req) };
    },
    renderEvents(ctx, task, previous) {
      const status = task.status;
      const progress = Number(String(task.progress || "0").replace("%", ""));
      const state = { status: status, progress: progress };
      if (status === "SUCCESS")
        return { events: previous?.status === status ? [] : [{ type: "output", data: responsesVideoText(ctx) }], state: state, done: true };
      if (status === "FAILURE")
        return { events: [{ type: "error", code: "task_failed", message: task.fail_reason || "Video generation failed" }], state: state, done: true };
      const events = previous?.status === status && previous.progress === progress ? [] : [{ type: "progress", message: status.toLowerCase(), progress: progress }];
      return { events: events, state: state, done: false };
    },
    renderFinal(ctx) {
      return {
        output: [{ type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text: responsesVideoText(ctx), annotations: [], logprobs: [] }] }],
        metadata: { vendor: "higgsfield" },
      };
    },
  },
};
