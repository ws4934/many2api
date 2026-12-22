// The raw response remains available for inspection. Only a direct link
// to the Meta web checkpoint can become a navigation action.
const checkpoint = /^https:\/\/auth\.meta\.com\/checkpoints\/[0-9]+\/?(?:\?source_app_id=[0-9]+)?$/;

export function metaCheckpointUrl(body: string | undefined): string | undefined {
  if (!body) return;
  try {
    const value: unknown = JSON.parse(body);
    if (!value || typeof value !== "object" || !("type" in value) || value.type !== "checkpointRequired" ||
      !("checkpoint_url" in value) || typeof value.checkpoint_url !== "string") return;
    if (checkpoint.test(value.checkpoint_url)) return value.checkpoint_url;
  } catch {
    return;
  }
}
