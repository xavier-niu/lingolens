import { t } from "./i18n.js"

export interface Preset {
  label?: string // a brand name
  labelKey?: string // or a translated one (i18n.js)
  kind: "anthropic" | "openai" | "fake"
  base_url: string
  model: string
  models: string[]
  noteKey?: string
  devOnly?: boolean
}

export const PRESETS: Record<string, Preset> = {
  anthropic: { label: "Anthropic (Claude)", kind: "anthropic", base_url: "", model: "claude-opus-5-5",
    models: ["claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "claude-fable-5-1"], noteKey: "note.anthropic" },
  openai: { label: "OpenAI", kind: "openai", base_url: "https://api.openai.com/v1", model: "", models: [], noteKey: "note.openai" },
  deepseek: { label: "DeepSeek", kind: "openai", base_url: "https://api.deepseek.com/v1", model: "deepseek-chat",
    models: ["deepseek-chat", "deepseek-reasoner"] },
  openrouter: { label: "OpenRouter", kind: "openai", base_url: "https://openrouter.ai/api/v1", model: "", models: [], noteKey: "note.openrouter" },
  litellm: { label: "LiteLLM Proxy", kind: "openai", base_url: "http://localhost:4000/v1", model: "", models: [], noteKey: "note.litellm" },
  qwen: { labelKey: "preset.qwen", kind: "openai", base_url: "https://dashscope.aliyuncs.com/compatible-mode/v1",
    model: "qwen-plus", models: ["qwen-plus", "qwen-max", "qwen-turbo"] },
  moonshot: { label: "Moonshot / Kimi", kind: "openai", base_url: "https://api.moonshot.cn/v1", model: "", models: [] },
  ollama: { labelKey: "preset.ollama", kind: "openai", base_url: "http://localhost:11434/v1", model: "", models: [], noteKey: "note.ollama" },
  custom: { labelKey: "preset.custom", kind: "openai", base_url: "", model: "", models: [] },
  fake: { labelKey: "preset.fake", kind: "fake", base_url: "", model: "fake", models: [], devOnly: true, noteKey: "note.fake" },
}

export const presetLabel = (p: Preset): string => p.label || t(p.labelKey!)

// A saved model as the server sends it (never its key).
export interface SavedModel {
  preset: string
  name?: string
  kind: string
  base_url: string
  model: string
  routing?: { sort?: string; order?: string[]; ignore?: string[] }
  added?: string
}

// What a saved model is called: its name, or "{preset}:{model}" without one.
export function modelName(conf: Partial<SavedModel> | undefined, id = ""): string {
  if (!conf) return ""
  if (conf.name) return conf.name
  const p = PRESETS[conf.preset || id]
  const label = p ? presetLabel(p) : conf.preset || id
  return conf.model && p?.kind !== "fake" ? `${label}:${conf.model}` : label
}

// The saved models in the order they were saved (those from before saved
// models first).
export function savedModels(providers: Record<string, SavedModel> | undefined): [string, SavedModel][] {
  return Object.entries(providers || {}).sort(([a, x], [b, y]) =>
    (x.added || "").localeCompare(y.added || "") || a.localeCompare(b))
}
