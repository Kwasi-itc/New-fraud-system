"use client";
import { label, pretty, Text } from "./shared";

/** Readable one-line rendering of a rule-language AST; the raw text stays visible when it does not parse. */
export function Formula({ value }: { value: string }) {
  let text = value;
  try {
    const render = (v: unknown, depth = 0): string => {
      if (depth > 12) return "…";
      if (!v || typeof v !== "object" || Array.isArray(v)) return pretty(v);
      const n = v as Record<string, unknown>;
      if ("constant" in n) return pretty(n.constant);
      const children = Array.isArray(n.children)
        ? n.children.map((c) => render(c, depth + 1))
        : [];
      const named =
        n.named_children && typeof n.named_children === "object"
          ? Object.entries(n.named_children).map(
              ([k, v]) => `${label(k)}: ${render(v, depth + 1)}`,
            )
          : [];
      return `${label(String(n.function ?? "condition"))}(${[...children, ...named].join(", ")})`;
    };
    text = render(JSON.parse(value));
  } catch {
    /* Legacy invalid AST remains visible as supplied text. */
  }
  return (
    <p className="break-words rounded-lg bg-slate-50 p-3 font-mono text-xs leading-6 [overflow-wrap:anywhere]">
      <Text>{text}</Text>
    </p>
  );
}
