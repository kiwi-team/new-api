// The host accepts at most one hour per second-based usage fact.
const MAX_SECONDS = 3600;
const vendorFields = ["audio", "resolution", "motion_prompt",
  "motion_expressiveness", "output_width", "output_height", "callback_url", "callback_id"];

export const meta = {
  apiVersion: 1,
  key: "heygen",
  name: "HeyGen",
  icon: "text:HG",
  version: "2.1.0",
  author: { name: "QuantumNous" },
  description: { en: "HeyGen Avatar 6 video generation from reference media and speech audio", zh: "HeyGen Avatar 6 参考素材与语音驱动的数字人视频生成" },
  baseUrl: "https://api.heygen.com",
  models: ["heygen-avatar-6", "heygen-avatar-6-turbo"],
  fetchMode: "per_task",
  upstreams: ["vendor"],
  protocols: ["openai_video"],
  requiredCapabilities: ["billing-pending@1"],
  usageSchema: {
    seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } },
    resolution: { enum: ["1080p", "2k"], description: { en: "Output video resolution", zh: "输出视频分辨率" } },
  },
  usageExamples: [
    { label: "1080p · 10s", facts: { seconds: 10, resolution: "1080p" } },
    { label: "2K · 10s", facts: { seconds: 10, resolution: "2k" } },
  ],
};

function object(value) {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function httpsURL(value, field) {
  if (typeof value !== "string" || !/^https:\/\/[^\s/?#@\\]+(?:[/?][^\s#\\]*)?$/i.test(value))
    throw new Error(field + " must be an HTTPS URL");
  return value;
}

function asset(value, kind) {
  if (typeof value === "string") {
    if (!value.startsWith("data:")) return { type: "url", url: httpsURL(value, kind) };
    const comma = value.indexOf(",");
    const header = /^data:([\w.+-]+\/[\w.+-]+);base64$/i.exec(value.slice(0, comma));
    if (comma < 0 || !header) throw new Error("Invalid " + kind + " data URL");
    value = { type: "base64", media_type: header[1], data: value.slice(comma + 1) };
  }
  if (object(value)) {
    if (value.type === "url") return { type: "url", url: httpsURL(value.url, kind) };
    if (value.type === "asset_id" && typeof value.asset_id === "string" && value.asset_id.trim())
      return { type: "asset_id", asset_id: value.asset_id };
    if (value.type === "base64" && typeof value.media_type === "string" && value.media_type.startsWith(kind + "/") &&
        typeof value.data === "string" && value.data.length)
      return { type: "base64", media_type: value.media_type, data: value.data };
  }
  throw new Error("Invalid " + kind + " asset");
}

function addReference(body, kind, media) {
  const field = "reference_" + kind + "s";
  if (body[field]) throw new Error("Provide at most one reference " + kind);
  body[field] = [media];
}

function avatarRequest(req, files) {
  const metadata = req.metadata === undefined ? {} : req.metadata;
  if (!object(metadata)) throw new Error("metadata must be an object");
  for (const name of Object.keys(metadata)) {
    if (["references", "reference_images", "reference_videos"].includes(name)) throw new Error("Put reference images and videos in the top-level references array");
    if (!vendorFields.includes(name)) throw new Error("Unsupported HeyGen metadata field: " + name);
  }
  for (const name of Object.keys(req)) {
    if (["model", "metadata", "prompt", "size", "resolution", "references"].includes(name)) continue;
    if (["image", "images", "input_reference", "reference_images", "reference_videos"].includes(name)) throw new Error("Put reference images and videos in the top-level references array");
    if (vendorFields.includes(name)) throw new Error("Use metadata." + name + " for this HeyGen parameter");
    if (name === "seconds" || name === "duration") throw new Error("The speech audio determines the HeyGen video duration");
    throw new Error("Unsupported HeyGen video field: " + name);
  }

  if (metadata.audio == null) throw new Error("Speech audio is required in metadata.audio");
  const body = { audio: asset(metadata.audio, "audio") };
  if (req.references !== undefined && (!Array.isArray(req.references) || req.references.length > 2))
    throw new Error("references accepts at most one image and one video");
  for (const ref of req.references || []) {
    const role = ref?.role;
    const roleKind = role === "first_frame" ? "image" : typeof role === "string" ? role.replace(/^reference_/, "") : null;
    const kind = ref?.type ?? roleKind;
    if (kind === "audio") throw new Error("Put speech audio in metadata.audio");
    if (!["image", "video"].includes(kind) || (role !== undefined && roleKind !== kind))
      throw new Error("Unsupported HeyGen reference type or role");
    const sources = ["url", "asset_id", "data"].filter(key => ref[key] !== undefined);
    if (sources.length !== 1) throw new Error("Each reference needs exactly one of url, asset_id or base64 data");
    const media = ref.url !== undefined ? ref.url : { ...ref, type: ref.asset_id !== undefined ? "asset_id" : "base64" };
    addReference(body, kind, asset(media, kind));
  }
  for (const file of files) {
    const kind = file.mimeType?.split("/")[0];
    if (file.field !== "references" || !["image", "video"].includes(kind))
      throw new Error("Upload reference images and videos in references and put speech audio in metadata.audio");
    addReference(body, kind, { type: "base64", media_type: file.mimeType,
      data: { __fileRef: file.ref, encoding: "base64", maxBytes: 32 * 1024 * 1024 } });
  }
  if (!body.reference_images && !body.reference_videos) throw new Error("An image or video is required in references");

  for (const [top, native] of [["prompt", "motion_prompt"], ["resolution", "resolution"]]) {
    if (req[top] !== undefined && metadata[native] !== undefined && req[top] !== metadata[native])
      throw new Error("Conflicting " + top + " and metadata." + native);
    const value = req[top] ?? metadata[native];
    if (value !== undefined) body[native] = value;
  }
  body.resolution ??= "1080p";
  if (!["1080p", "2k"].includes(body.resolution)) throw new Error("resolution must be 1080p or 2k");
  if (body.motion_prompt != null && (typeof body.motion_prompt !== "string" || body.motion_prompt.length > 2400 || !body.motion_prompt.trim() || Array.from(body.motion_prompt).length > 1200))
    throw new Error("motion_prompt must contain 1 to 1200 characters");
  if (metadata.motion_expressiveness !== undefined) {
    if (!["default", "less"].includes(metadata.motion_expressiveness)) throw new Error("motion_expressiveness must be default or less");
    body.motion_expressiveness = metadata.motion_expressiveness;
  }
  let width = metadata.output_width, height = metadata.output_height;
  if (req.size !== undefined) {
    const size = typeof req.size === "string" && /^(\d+)x(\d+)$/.exec(req.size);
    if (!size) throw new Error("size must be WIDTHxHEIGHT");
    if ((width != null && width !== Number(size[1])) || (height != null && height !== Number(size[2]))) throw new Error("Conflicting output dimensions");
    width = Number(size[1]);
    height = Number(size[2]);
  }
  if (width != null || height != null) {
    if (![width, height].every(n => Number.isSafeInteger(n) && n > 0 && n % 2 === 0)) throw new Error("Both output dimensions must be positive even integers");
    body.output_width = width;
    body.output_height = height;
  }
  if (metadata.callback_url != null) body.callback_url = httpsURL(metadata.callback_url, "callback_url");
  if (metadata.callback_id != null) {
    if (typeof metadata.callback_id !== "string" || metadata.callback_id.length > 512 || Array.from(metadata.callback_id).length > 256) throw new Error("callback_id must be a string of up to 256 characters");
    body.callback_id = metadata.callback_id;
  }
  return body;
}

export const protocols = {
  openai_video: {
    decodeRequest(ctx) {
      let req;
      if (ctx.body.kind === "json" && object(ctx.body.value)) req = ctx.body.value;
      else if (ctx.body.kind === "multipart") {
        req = Object.create(null);
        for (const [name, values] of Object.entries(ctx.body.fields || {})) {
          if (values.length !== 1) throw new Error(name + " must be supplied once");
          req[name] = ["metadata", "references"].includes(name) ? JSON.parse(values[0]) : values[0];
        }
      } else throw new Error("A JSON or multipart video request is required");
      return { kind: "submit", model: ctx.model, action: "reference_to_video", requestBody: avatarRequest(req, ctx.body.files || []) };
    },
    render(ctx, task) {
      const data = task.data?.data;
      if (task.status === "SUCCESS" && data) {
        const url = ctx.resultUrl || data.video_url;
        const video = { url, video_url: url };
        if (billableDuration(data) !== null) video.seconds = String(data.duration);
        if (data.width && data.height) video.size = data.width + "x" + data.height;
        return video;
      }
      if (task.status === "FAILURE") return { error: { code: data?.failure_code || "task_failed", message: task.fail_reason } };
      return {};
    },
  },
};

function vendorRequest(ctx, path) {
  return { method: "GET", url: ctx.baseUrl.replace(/\/+$/, "") + path, headers: { "X-Api-Key": ctx.apiKey } };
}

export function buildSubmitRequest(ctx) {
  const body = { ...ctx.requestBody, model: ctx.upstreamModel || ctx.model };
  if (!object(body.audio) || (!body.reference_images && !body.reference_videos))
    throw new Error("Submit the HeyGen audio and reference media through /v1/videos");
  // The output follows the audio. If we cannot measure it before submission,
  // reserve the host's maximum instead of trusting a client duration hint.
  let measured;
  try {
    let url = body.audio.url;
    if (body.audio.type === "asset_id" && /^[\w-]+$/.test(body.audio.asset_id)) {
      const response = utils.fetch(vendorRequest(ctx, "/v3/assets/" + encodeURIComponent(body.audio.asset_id)));
      if (response.status === 200) url = response.body?.data?.url;
    }
    if (url) {
      const probe = utils.fetch({ url, credentialless: true, responseType: "audio_duration" });
      if (probe.status === 200) measured = probe.body?.seconds;
    }
  } catch (_) {
    // Restricted asset reads, unsupported codecs and large files use the reservation limit.
  }
  if (Number.isFinite(measured) && measured > MAX_SECONDS) throw new Error("Speech audio exceeds the gateway's 3600-second billing limit");
  const request = vendorRequest(ctx, "/v3/models/avatars");
  request.passthroughSubmitErrors = true;
  request.method = "POST";
  request.headers["Content-Type"] = "application/json";
  if (ctx.publicTaskId) request.headers["Idempotency-Key"] = ctx.publicTaskId;
  request.body = body;
  request.state = { seconds: Number.isFinite(measured) && measured > 0 ? measured : MAX_SECONDS, resolution: body.resolution };
  return request;
}

export function extractUsage(ctx) {
  return ctx.usagePurpose === "billing_ratios" ? null : ctx.state;
}

export function parseSubmitResponse(ctx, response) {
  const data = response.body?.data;
  if (typeof data?.video_id !== "string" || !data.video_id.trim()) throw new Error("HeyGen did not return a video_id");
  return { taskId: data.video_id, taskData: { data: { status: data.status } } };
}

export function buildQueryRequest(ctx) {
  return vendorRequest(ctx, "/v3/models/videos/" + encodeURIComponent(ctx.taskId));
}

function billableDuration(data) {
  const seconds = data?.duration;
  return Number.isFinite(seconds) && seconds > 0 && seconds <= MAX_SECONDS ? seconds : null;
}

export function parseTaskResult(ctx, body) {
  const data = body?.data;
  switch (data?.status) {
    case "pending": return { status: "QUEUED" };
    case "processing": return { status: "IN_PROGRESS" };
    case "completed":
      if (!data.video_url) return { status: "UNKNOWN", reason: "HeyGen has not returned the video URL" };
      return { status: "SUCCESS", progress: "100%", storeVideoUrl: httpsURL(data.video_url, "video_url"),
        billingPending: billableDuration(data) === null };
    case "failed":
    case "cancelled": return { status: "FAILURE", reason: data.failure_message || data.failure_code || "HeyGen task " + data.status };
    default: return { status: "UNKNOWN", reason: "Unrecognized HeyGen task status" };
  }
}

export function extractUsageOnComplete(ctx, result, body) {
  const seconds = billableDuration(body?.data);
  return result.status === "SUCCESS" && seconds !== null ? { seconds } : null;
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" && task.data?.data?.video_url ? [{ key: "video", type: "video", mimeType: "video/mp4" }] : [];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  if (ctx.resultUrl) return { method: ctx.clientRequest.method, url: ctx.resultUrl, credentialless: true };
  const fresh = utils.fetch(buildQueryRequest({ ...ctx, taskId: ctx.upstreamTaskId }));
  if (fresh.status !== 200 || fresh.body?.data?.status !== "completed") throw new Error("HeyGen video is unavailable");
  return { method: ctx.clientRequest.method, url: httpsURL(fresh.body.data.video_url, "video_url"), credentialless: true };
}
