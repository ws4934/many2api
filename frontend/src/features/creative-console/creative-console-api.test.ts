import assert from "node:assert/strict";
import { describe, it } from "node:test";

import { apiErrorFromResponse, createChatResponse, createVideo, describeError, editVideo, extendVideo, generateImage, getImageJob, getVideo, imageGenerationBody, imageJobState, imageJobsRefetchInterval, listVoices, refreshImageJobs, submitImageJob, synthesizeSpeech, transcribeSpeech } from "./creative-console-api.ts";
import { setAccessToken } from "../../shared/api/client.ts";

describe("administrator pinned-account requests", () => {
  it("keeps the protocol body and uses separate administrator and client credentials", async (t) => {
    setAccessToken("admin-test");
    t.after(() => setAccessToken(null));
    t.mock.method(globalThis, "fetch", async (url: string | URL | Request, init?: RequestInit) => {
      assert.equal(url, "/api/admin/v1/creative/images/generations");
      const headers = new Headers(init?.headers);
      assert.equal(headers.get("Authorization"), "Bearer admin-test");
      assert.equal(headers.get("X-Client-Key"), "client-test");
      assert.equal(headers.get("X-Creative-Account-ID"), "42");
      assert.equal(init?.credentials, "include");
      const body = JSON.parse(String(init?.body));
      assert.equal(body.model, "image-test");
      assert.equal(body.n, 3);
      assert.equal("account_id" in body, false);
      return Response.json({ data: [{ url: "https://example.test/image.png" }] });
    });
    await generateImage({ apiKey: "client-test", accountId: "42", basicProtocol: false, model: "image-test", prompt: "test", params: { count: 3 } });
  });

  it("carries the selected account through chat, queued images, video operations and voice", async (t) => {
    const paths: string[] = [];
    t.mock.method(globalThis, "fetch", async (url: string | URL | Request, init?: RequestInit) => {
      paths.push(String(url));
      assert.equal(new Headers(init?.headers).get("X-Creative-Account-ID"), "42");
      assert.equal(new Headers(init?.headers).get("X-Client-Key"), "client-test");
      if (String(url).includes("tts/voices")) return Response.json({ voices: [] });
      if (String(url).endsWith("/tts")) return Response.json({ audio: "dGVzdA==", content_type: "audio/mpeg" });
      if (String(url).endsWith("/stt")) return Response.json({ text: "test" });
      if (String(url).includes("/videos/")) return Response.json({ request_id: "video-test" });
      const body = JSON.parse(String(init?.body));
      return body.background ? Response.json({ id: "resp_img_test" }) : Response.json({ output: [{ type: "message", content: [{ type: "output_text", text: "test" }] }] });
    });
    const input = { apiKey: "client-test", accountId: "42", model: "model-test", prompt: "test" };
    await createChatResponse({ ...input, messages: [{ role: "user", content: "test" }], reasoningEffort: "auto", webSearch: false, xSearch: false });
    await submitImageJob({ ...input, params: { count: 1 } });
    await createVideo({ ...input, duration: 6, aspectRatio: "16:9", resolution: "720p" });
    await editVideo({ ...input, videoURL: "https://example.test/source.mp4" });
    await extendVideo({ ...input, videoURL: "https://example.test/source.mp4" });
    await listVoices(input);
    await synthesizeSpeech({ ...input, text: "test", voiceId: "eve", language: "zh" });
    await transcribeSpeech({ ...input, file: new File(["test"], "test.wav", { type: "audio/wav" }) });
    assert.equal(paths.length, 8);
    assert.ok(paths.every((path) => path.startsWith("/api/admin/v1/creative/")));
  });

  it("never replays pinned generation after authentication or upstream failures", async (t) => {
    for (const status of [401, 402, 429, 502]) {
      let requests = 0;
      const mock = t.mock.method(globalThis, "fetch", async () => {
        requests++;
        return Response.json({ error: { message: "test failure", code: "test_failure" } }, { status });
      });
      await assert.rejects(generateImage({ apiKey: "client-test", accountId: "42", basicProtocol: true, model: "image-test", prompt: "test", params: { count: 1 } }));
      assert.equal(requests, 1);
      mock.mock.restore();
    }
  });
});

describe("video generation inputs", () => {
  it("keeps Muse audio files distinct from voice IDs", async (t) => {
    t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      assert.deepEqual(body.reference_videos, [{ url: "https://example.com/v.mp4" }]);
      assert.deepEqual(body.audios, ["https://example.com/a.wav"]);
      assert.equal(body.reference_audios, undefined);
      return Response.json({ request_id: "test" });
    });
    await createVideo({ model: "muse-video-2.0", apiKey: "test", prompt: "@Video1 @Audio1", referenceVideos: ["https://example.com/v.mp4"], audioURLs: ["https://example.com/a.wav"], aspectRatio: "21:9", duration: 30, resolution: "720p" });
  });

  it("sends Muse edit and extension parameters with the source", async (t) => {
    const bodies: unknown[] = [];
    t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      bodies.push(JSON.parse(String(init?.body)));
      return Response.json({ request_id: "test" });
    });
    const args = { model: "muse-video-2.0", apiKey: "test", prompt: "scene", videoFileID: "file", aspectRatio: "21:9", duration: 30, resolution: "720p" };
    await editVideo(args);
    await extendVideo(args);
    const expected = { model: args.model, prompt: args.prompt, video: { file_id: "file" }, aspect_ratio: "21:9", duration: 30, resolution: "720p" };
    assert.deepEqual(bodies, [expected, expected]);
  });

  it("preserves last frames, ordered keyframes and all three audio states", async (t) => {
    for (const generateAudio of [undefined, false, true]) {
      const mock = t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
        const body = JSON.parse(String(init?.body));
        assert.deepEqual(body.last_frame, { url: "https://example.com/last.png" });
        assert.deepEqual(body.keyframes, [
          { image: { file_id: "file_key" }, timestamp_s: 1 / 3 },
          { image: { url: "https://example.com/key.png" }, timestamp_s: 4 },
        ]);
        assert.equal("generate_audio" in body, generateAudio !== undefined);
        assert.equal(body.generate_audio, generateAudio);
        return Response.json({ request_id: "video_pinned" });
      });
      await createVideo({ apiKey: "test", model: "video15", prompt: "", duration: 6, aspectRatio: "16:9", resolution: "720p",
        lastFrame: { url: "https://example.com/last.png" }, keyframes: [{ fileId: "file_key", timestampSeconds: 1 / 3 }, { url: "https://example.com/key.png", timestampSeconds: 4 }], generateAudio });
      mock.mock.restore();
    }
  });
  it("sends a pinned first frame, all 14 ordered references, and a voice together", async (t) => {
    const references = Array.from({ length: 14 }, (_, index) => index % 2 ? { fileId: `file_${index}` } : { url: `https://example.com/${index}.png` });
    t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      assert.deepEqual(body.image, { file_id: "file_first" });
      assert.deepEqual(body.reference_images, references.map((item) => item.fileId ? { file_id: item.fileId } : { url: item.url }));
      assert.deepEqual(body.reference_audios, [{ voice_id: "eve" }]);
      assert.equal(body.duration, 15);
      assert.equal(body.resolution, "720p");
      return new Response(JSON.stringify({ request_id: "video_combined" }));
    });
    assert.equal(await createVideo({ apiKey: "test", model: "renamed-video", prompt: "animate", imageFileID: "file_first", referenceImages: references,
      referenceVoiceIds: ["eve"], duration: 15, aspectRatio: "16:9", resolution: "720p" }), "video_combined");
  });
});

describe("image generation body", () => {
  it("uses the same model and switches to edits with five ordered references", async (t) => {
    const imageURLs = Array.from({ length: 5 }, (_, index) => `https://example.com/${index}.png`);
    t.mock.method(globalThis, "fetch", async (url: string | URL | Request, init?: RequestInit) => {
      assert.equal(url, "/v1/images/edits");
      const body = JSON.parse(String(init?.body));
      assert.equal(body.model, "renamed-web-image");
      assert.deepEqual(body.images, imageURLs.map((url) => ({ url, type: "image_url" })));
      assert.equal("quality" in body, false);
      assert.equal("resolution" in body, false);
      assert.equal(new Headers(init?.headers).get("X-Request-ID"), "req-edit");
      return Response.json({ data: [{ url: "https://example.com/result.png" }] });
    });
    assert.deepEqual(await generateImage({ apiKey: "qa", basicProtocol: false, model: "renamed-web-image", prompt: "combine", params: { count: 1, aspectRatio: "21:9" }, imageURLs, requestId: "req-edit" }), [{ url: "https://example.com/result.png", revisedPrompt: undefined }]);
  });

  it("submits a Web batch once and reads every archived output in order", async (t) => {
    const fetch = t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      assert.equal(body.tools[0].n, 3);
      return Response.json({ id: "resp_img_batch" });
    });
    await submitImageJob({ apiKey: "test", model: "chatgpt/gpt-image-2.6", prompt: "fox", params: { count: 3 } });
    assert.equal(fetch.mock.callCount(), 1);
    assert.deepEqual(imageJobState({ status: "completed", asset_id: "a", asset_ids: ["a", "b", "a", ""] }, "req"), { done: true, succeeded: true, assetIds: ["a", "b"] });
  });

  it("retains reference images in durable ChatGPT image submissions", async (t) => {
    t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      assert.equal(new Headers(init?.headers).get("Idempotency-Key"), "image:job-1");
      assert.deepEqual(body.input, [{ role: "user", content: [{ type: "input_text", text: "edit" }, { type: "input_image", image_url: "https://example.com/source.png" }] }]);
      return Response.json({ id: "resp_img_edit" });
    });
    assert.equal(await submitImageJob({ apiKey: "qa", requestId: "job-1", model: "gpt-image-2.5", prompt: "edit", params: { count: 1 }, imageURLs: ["https://example.com/source.png"] }), "resp_img_edit");
  });
  it("sends size and quality on basic routes, defaulting both to auto", () => {
    assert.deepEqual(
      imageGenerationBody({ basicProtocol: true, model: "gpt-image-2.5", prompt: "cat", params: { count: 2, size: "1536x1024", quality: "high", aspectRatio: "16:9" } }),
      { model: "gpt-image-2.5", prompt: "cat", n: 2, size: "1536x1024", quality: "high", output_format: "png", response_format: "url" },
    );
    assert.deepEqual(
      imageGenerationBody({ basicProtocol: true, model: "gpt-image-2.5", prompt: "cat", params: { count: 1 } }),
      { model: "gpt-image-2.5", prompt: "cat", n: 1, size: "auto", quality: "auto", output_format: "png", response_format: "url" },
    );
  });

  it("sends aspect ratio and resolution on Grok routes and quality only when set", () => {
    assert.deepEqual(
      imageGenerationBody({ basicProtocol: false, model: "grok-imagine-image-2.0", prompt: "cat", params: { count: 1, aspectRatio: "16:9", resolution: "2k", quality: "low" } }),
      { model: "grok-imagine-image-2.0", prompt: "cat", n: 1, aspect_ratio: "16:9", resolution: "2k", quality: "low", stream: false, response_format: "url" },
    );
    const body = imageGenerationBody({ basicProtocol: false, model: "grok-imagine-image", prompt: "cat", params: { count: 4, aspectRatio: "1:1", resolution: "1k", size: "1024x1024" } });
    assert.equal("quality" in body, false);
    assert.equal("size" in body, false);
  });
});

describe("api errors", () => {
  it("reads the error body and the gateway X-Request-ID header", () => {
    const response = new Response(null, { status: 502, headers: { "X-Request-ID": "req_abc" } });
    const error = apiErrorFromResponse(response, JSON.stringify({ error: { message: "上游服务暂不可用", type: "server_error", code: "upstream_unavailable", param: null } }));
    assert.equal(error.status, 502);
    assert.deepEqual(describeError(error), { message: "上游服务暂不可用", code: "upstream_unavailable", requestId: "req_abc" });
  });

  it("falls back to the raw body, then the status text", () => {
    const plain = apiErrorFromResponse(new Response(null, { status: 504, statusText: "Gateway Timeout" }), "upstream timed out\n");
    assert.deepEqual(describeError(plain), { message: "upstream timed out", code: undefined, requestId: undefined });
    assert.equal(apiErrorFromResponse(new Response(null, { status: 504, statusText: "Gateway Timeout" }), "").message, "Gateway Timeout");
  });

  it("describes non-API failures by message only", () => {
    assert.deepEqual(describeError(new Error("Failed to fetch")), { message: "Failed to fetch" });
    assert.deepEqual(describeError("boom"), { message: "boom" });
  });
});

describe("image job state", () => {
  it("polls the compact status view and uses its asset ID", async (t) => {
    t.mock.method(globalThis, "fetch", async (url: string) => {
      assert.equal(url, "/v1/responses/resp_img_1?view=status");
      return Response.json({ id: "resp_img_1", status: "completed", asset_id: "img_result" });
    });
    assert.deepEqual(await getImageJob({ apiKey: "k", id: "resp_img_1", requestId: "rec" }), { done: true, succeeded: true, assetId: "img_result" });
  });

  it("maps Responses statuses to settled outcomes", () => {
    assert.deepEqual(imageJobState({ status: "queued" }, "rec_1"), { done: false, succeeded: false });
    assert.deepEqual(imageJobState({ status: "in_progress" }, "rec_1"), { done: false, succeeded: false });
    assert.deepEqual(imageJobState({ status: "completed" }, "rec_1"), { done: true, succeeded: true });
    assert.deepEqual(imageJobState({ id: "resp_img_1", status: "failed", error: { code: "server_error", message: "生成结果暂时无法确认" } }, "rec_1"), { done: true, succeeded: false, error: { message: "生成结果暂时无法确认", code: "server_error", requestId: "rec_1" } });
    assert.deepEqual(imageJobState({ status: "cancelled" }, "rec_1-1"), { done: true, succeeded: false, error: { message: "cancelled", code: undefined, requestId: "rec_1-1" } });
  });

  it("reports the submit request ID, not the job ID, for a vanished job", async (t) => {
    t.mock.method(globalThis, "fetch", async () => new Response(JSON.stringify({ error: { code: "not_found", message: "gone" } }), { status: 404 }));
    assert.deepEqual(await getImageJob({ apiKey: "k", id: "resp_img_1", requestId: "rec_1-2" }), { done: true, succeeded: false, error: { message: "gone", code: "not_found", requestId: "rec_1-2" } });
  });

  it("rejects on other errors so polling stops instead of ending the job", async (t) => {
    t.mock.method(globalThis, "fetch", async () => new Response(JSON.stringify({ error: { code: "result_unavailable", message: "Image result unavailable" } }), { status: 503 }));
    await assert.rejects(getImageJob({ apiKey: "k", id: "resp_img_1", requestId: "rec_1" }), { status: 503, code: "result_unavailable" });
  });
});

describe("image job polling", () => {
  const done = { done: true, succeeded: true };
  const running = { done: false, succeeded: false };

  it("fetches only jobs that have not finished", async () => {
    const fetched: string[] = [];
    const states = await refreshImageJobs(["a", "b", "c"], [done, running], async (id) => { fetched.push(id); return done; });
    assert.deepEqual(fetched, ["b", "c"]);
    assert.deepEqual(states, [done, done, done]);
  });

  it("polls until every job finished and pauses after a failed poll", () => {
    assert.equal(imageJobsRefetchInterval({ status: "pending" }), 4000);
    assert.equal(imageJobsRefetchInterval({ status: "success", data: [done, running] }), 4000);
    assert.equal(imageJobsRefetchInterval({ status: "success", data: [done, done] }), false);
    assert.equal(imageJobsRefetchInterval({ status: "error" }), false);
    assert.equal(imageJobsRefetchInterval({ status: "error", data: [running] }), false);
  });
});

describe("video protocol compatibility", () => {
  it("passes one stable key through each create operation and accepts task ID aliases", async (t) => {
    const input = { apiKey: "test", idempotencyKey: "video:record-1", model: "example", prompt: "test", videoURL: "https://example.test/source.mp4" };
    t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      assert.equal(new Headers(init?.headers).get("Idempotency-Key"), input.idempotencyKey);
      return Response.json({ task_id: "task" });
    });
    assert.equal(await createVideo({ ...input, duration: 6, aspectRatio: "16:9", resolution: "720p" }), "task");
    assert.equal(await editVideo(input), "task");
    assert.equal(await extendVideo(input), "task");
  });

  it("keeps polling non-terminal statuses and reads completion and failure details", async (t) => {
    const input = { apiKey: "test", requestId: "task" };
    const results = [
      { status: "queued" }, { status: "processing" }, { status: "in_progress" },
      { status: "completed", seconds: "15", url: "https://example.test/result.mp4" },
      { status: "failed", error: { code: "internal_error", reason: "submission_uncertain", message: "check original" } },
    ];
    t.mock.method(globalThis, "fetch", async () => Response.json(results.shift()));
    for (let i = 0; i < 3; i++) assert.equal((await getVideo(input)).status, "pending");
    const done = await getVideo(input);
    assert.equal(done.status, "done");
    assert.equal(done.video?.duration, 15);
    assert.equal(done.video?.url, "https://example.test/result.mp4");
    assert.equal((await getVideo(input)).error?.code, "submission_uncertain");
  });
});

describe("image output compatibility", () => {
  it("reports a failed call even inside a completed response", () => {
    const result = imageJobState({ status: "completed", output: [{ type: "image_generation_call", status: "failed", error: { code: "result_unavailable", message: "已移除" } }] }, "job");
    assert.deepEqual(result, { done: true, succeeded: false, error: { code: "result_unavailable", message: "已移除", requestId: "job" } });
  });

  it("respects image MIME and output format for base64 results", async (t) => {
    t.mock.method(globalThis, "fetch", async () => Response.json({ output_format: "webp", data: [{ b64_json: "AAAA" }, { b64_json: "BBBB", mime_type: "image/gif" }] }));
    const results = await generateImage({ apiKey: "qa", model: "m", basicProtocol: true, prompt: "test", params: { count: 2 } });
    assert.deepEqual(results.map((item) => item.url), ["data:image/webp;base64,AAAA", "data:image/gif;base64,BBBB"]);
  });
});

describe("Studio image formats", () => {
  it("uses the same GIF controls on synchronous and resumable routes", async (t) => {
    const input = { model: "art", prompt: "loop", params: { count: 1, outputFormat: "gif", frameCount: 5, frameDurationMS: 120 } };
    const expected = { output_format: "gif", frame_count: 5, frame_duration_ms: 120, size: "auto", quality: "auto" };
    assert.deepEqual(imageGenerationBody({ ...input, basicProtocol: true }), { ...expected, n: 1, model: "art", prompt: "loop", response_format: "url" });
    t.mock.method(globalThis, "fetch", async (_url: string | URL | Request, init?: RequestInit) => {
      const body = JSON.parse(String(init?.body));
      assert.deepEqual(body.tools, [{ type: "image_generation", ...expected }]);
      return Response.json({ id: "resp_img_gif" });
    });
    assert.equal(await submitImageJob({ ...input, apiKey: "qa" }), "resp_img_gif");
  });
});
