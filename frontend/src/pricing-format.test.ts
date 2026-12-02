import { describe, expect, it } from "vitest";

import { formatModelCost, formatSavings } from "./pricing-format";

describe("formatSavings", () => {
  it("presents positive savings as an estimate", () => {
    expect(formatSavings(92642)).toBe("saved around $92,642.00");
  });

  it("presents a negative saving as an estimated cost", () => {
    expect(formatSavings(-3.25)).toBe("cost around $3.25");
  });
});

describe("formatModelCost", () => {
  it("marks OpenRouter routes as approximate", () => {
    expect(formatModelCost("openrouter/deepseek/deepseek-v4-pro", 3.25)).toBe(
      "≈ $3.25",
    );
  });

  it("leaves other routes as plain estimates", () => {
    expect(formatModelCost("opencode/kimi-k3", 3.25)).toBe("$3.25");
    expect(formatModelCost("claude-opus-5-5", 3.25)).toBe("$3.25");
  });
});
