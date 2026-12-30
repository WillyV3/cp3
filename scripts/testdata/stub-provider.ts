import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

// Registers the local scripted model served by stub-model.py as `stub/scripted`.
export default function (pi: ExtensionAPI) {
  pi.registerProvider("stub", {
    name: "stub",
    baseUrl: `http://127.0.0.1:${process.env.STUB_PORT}/v1`,
    api: "openai-completions",
    apiKey: "none",
    models: [
      {
        id: "scripted",
        name: "scripted",
        reasoning: false,
        input: ["text"],
        contextWindow: 128000,
        maxTokens: 16384,
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
      },
    ],
  });
}
