// A tiny support agent, instrumented the Bronto way (see instrumentation.ts).
import { log, shutdown, telemetryOptions } from "./instrumentation.ts";
import { createOpenAI } from "@ai-sdk/openai";
import { generateText, isStepCount, tool } from "ai";
import { z } from "zod";

const openai = createOpenAI({
  baseURL: process.env.OPENAI_BASE_URL ?? "https://api.openai.com/v1",
  apiKey: process.env.OPENAI_API_KEY ?? "mock-key",
});

const tools = {
  lookup_order: tool({
    description: "Look up the status of an order.",
    inputSchema: z.object({ order_id: z.string() }),
    execute: async ({ order_id }) => {
      log(`looking up order ${order_id}`);
      return `Order ${order_id}: shipped yesterday, arrives in 2 days.`;
    },
  }),
  refund_policy: tool({
    description: "Return the refund policy for a topic.",
    inputSchema: z.object({ topic: z.string() }),
    execute: async () => "Refunds are accepted within 30 days of delivery.",
  }),
};

async function main() {
  log("support conversation started");
  const result = await generateText({
    model: openai.chat(process.env.MODEL ?? "gpt-5-mini"),
    system: "You are a concise customer support agent.",
    prompt: "Where is my order A-1001, and can I get a refund?",
    tools,
    stopWhen: isStepCount(5),
    telemetry: { ...telemetryOptions, functionId: "support-agent" },
  });
  log("support conversation finished");
  console.log(result.text);
}

await main();
await shutdown();
