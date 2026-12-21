import { hasShape, isArrayOf, isOneOf } from "./decoder.ts";

const stages = ["connection", "dns", "tcp", "socks", "proxy_tls", "tunnel", "proxy", "tls", "write", "first_byte", "headers", "body"] as const;
export type ConnectionPhase = { stage: typeof stages[number]; durationMs: number };
export const isConnectionPhases = isArrayOf(hasShape({
  stage: isOneOf(...stages),
  durationMs: (value) => typeof value === "number" && Number.isSafeInteger(value) && value >= 0,
}));
