import { formatCost } from "./format";

export function formatSavings(usd: number): string {
  const action = usd < 0 ? "cost" : "saved";
  return `${action} around ${formatCost(Math.abs(usd))}`;
}

// OpenRouter sends each request to an upstream host it picks, at that host's
// price, and transcripts do not record which host served it. Akari prices
// OpenRouter usage at OpenRouter's listed rate for the model, so those figures
// are rougher than other rate-table estimates and the UI marks them.
export const APPROXIMATE_COST_NOTE =
  "OpenRouter's listed price. The actual charge depends on which host served each request.";

export function costIsApproximate(model: string): boolean {
  return model.startsWith("openrouter/");
}

export function formatModelCost(model: string, usd: number): string {
  return costIsApproximate(model) ? `≈ ${formatCost(usd)}` : formatCost(usd);
}
