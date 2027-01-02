import type { ModelRouteDTO } from "../../entities/model/types.ts";
import { isGrokProvider } from "../../entities/provider/provider-presentation.ts";
import type { ImageParams } from "./creative-console-api.ts";

type ImageRoute = Pick<ModelRouteDTO, "provider" | "upstreamModel">;

// Model responses prefix the upstream ID with its provider namespace.
function upstream(route: ImageRoute) {
  return route.upstreamModel.replace(/^(?:Web|Console|adobe)\//, "");
}

export function usesImageJobs(routes: readonly Pick<ModelRouteDTO, "asyncImages">[]): boolean {
  return routes.length > 0 && routes.every((route) => route.asyncImages === true);
}

const consoleRatios = ["1:1", "16:9", "9:16", "4:3", "3:4", "3:2", "2:3", "2:1", "1:2", "auto"];
const webRatios = [...consoleRatios, "19.5:9", "9:19.5", "20:9", "9:20"];
const web20Ratios = ["1:1", "16:9", "9:16", "4:3", "3:2", "2:3", "21:9", "5:2", "auto"];

export type ImageGenerationPolicy = {
  basicProtocol: boolean;
  aspectRatios: readonly string[];
  resolutions: readonly string[];
  qualities: readonly string[];
};

// A public ID can be renamed or shared by several providers. Only offer Grok
// controls every eligible target implements; the request cannot pin one route.
export function imageGenerationPolicy(routes: readonly ImageRoute[]): ImageGenerationPolicy {
  const basicProtocol = routes.length > 0 && routes.every((route) => !isGrokProvider(route.provider));
  if (basicProtocol || routes.length === 0) return { basicProtocol, aspectRatios: [], resolutions: [], qualities: [] };
  const ratios = routes.map((route) => {
    if (route.provider === "grok_console") return consoleRatios;
    if (route.provider === "grok_web" && upstream(route) === "grok-imagine-image-2.0") return web20Ratios;
    if (route.provider === "grok_web" && upstream(route) !== "grok-imagine-image") return webRatios;
    return [];
  });
  const consoleOnly = routes.every((route) => route.provider === "grok_console");
  return {
    basicProtocol,
    aspectRatios: ratios[0].filter((ratio) => ratios.every((values) => values.includes(ratio))),
    resolutions: consoleOnly ? ["1k", "2k"] : [],
    qualities: consoleOnly && routes.every((route) => upstream(route) === "grok-imagine-image-2.0") ? ["auto", "low", "medium"] : [],
  };
}

const codexGPTImage26 = /^(?:chatgpt\/)?codex-gpt-image-2\.6-(flare|sunburst)$/;

// Only offer a format if every matching route implements it. Codex GIF
// requires the native 2.6 engine; SVG is a text-only Web operation.
export function imageFormats(routes: readonly ImageRoute[], editing: boolean): string[] {
  if (!routes.length || !routes.every((route) => route.provider === "chatgpt")) return [];
  const formats = ["png", "jpeg", "webp"];
  const models = routes.map((route) => route.upstreamModel.replace(/^chatgpt\//, ""));
  if (models.every((id) => !id.startsWith("codex-") || codexGPTImage26.test(id))) formats.push("gif");
  if (!editing && models.every((id) => id.startsWith("gpt-image-"))) formats.push("svg");
  return formats;
}

const basicQualities = ["auto", "low", "medium", "high"];

// Only the native 2.6 engines draw above high.
export function basicImageQualities(routes: readonly ImageRoute[]): readonly string[] {
  const native = routes.length > 0 && routes.every((route) => route.provider === "chatgpt" && codexGPTImage26.test(route.upstreamModel));
  return native ? [...basicQualities, "xhigh", "max"] : basicQualities;
}

export function imageReferencePolicy(editRoutes: readonly ImageRoute[]) {
  const limits = editRoutes.map((route) => {
    const model = upstream(route);
    if (route.provider === "grok_console") return 3;
    if (route.provider === "grok_web" && model === "grok-imagine-image-2.0") return 5;
    if (route.provider === "muse") return 10;
    if (route.provider === "adobe") {
      if (model.startsWith("gpt-image/")) return 16;
      if (model.startsWith("gemini-flash/")) return 14;
    }
    return 8;
  });
  return { limit: limits.length ? Math.min(...limits) : 0 };
}

export function parseImageReferenceURLs(value: string) {
  const urls = value.split(/\r?\n/).map((url) => url.trim()).filter(Boolean);
  return { urls, invalid: urls.some((value) => {
    try { const url = new URL(value); return url.protocol !== "https:" || Boolean(url.username || url.password); }
    catch { return true; }
  }) };
}

// Use the same effective values for controls, outbound requests and new history
// records. Hidden Web options must not survive via an earlier Console selection.
export function imageGenerationParams(policy: ImageGenerationPolicy, params: ImageParams): ImageParams {
  if (policy.basicProtocol) return {
    count: params.count, size: params.size || "auto", quality: params.quality || "auto",
    ...(params.outputFormat ? { outputFormat: params.outputFormat } : {}),
    ...(params.outputFormat === "gif" ? { frameCount: params.frameCount, frameDurationMS: params.frameDurationMS } : {}),
  };
  const choose = (values: readonly string[], value: string | undefined) => value && values.includes(value) ? value : values[0];
  const aspectRatio = choose(policy.aspectRatios, params.aspectRatio);
  const resolution = choose(policy.resolutions, params.resolution);
  const quality = choose(policy.qualities, params.quality);
  return {
    count: params.count,
    ...(aspectRatio ? { aspectRatio } : {}),
    ...(resolution ? { resolution } : {}),
    ...(quality ? { quality } : {}),
  };
}
