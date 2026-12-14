// What the interface shows, in one store. The controllers in this folder (ported
// from the old app.js) change it; components read it. Objects that change many
// times a second or in place (the open book's progress, a conversation as its
// answer arrives) are mutated where they are, and `rev` is bumped to redraw.
import { create } from "zustand"
import { getLang } from "@/lib/i18n.js"

export type View = "boot" | "login" | "library" | "reader" | "settings" | "clip"
export type NetMode = "" | "offline" | "syncing" | "waiting" | "synced"

export interface Level { id: string; name: string; label: string; hint: string; vocab: number }
export interface ServerConfig {
  levels: Level[]
  default_level: string
  allow_fake: boolean
  needs_setup?: boolean
  gloss_version?: string
  turnstile_site_key?: string // set when sign-in asks Cloudflare Turnstile whether this is a person
}

export interface User { id: string | number; email: string; name?: string; is_admin?: boolean; prefs?: Partial<Prefs> }

export interface Prefs {
  level: string
  lang: string
  readSize: string
  readWidth: string
  theme: string
  readFont: string
  glossFont: string
  hideWords: boolean
  hidePhrases: boolean
}

export type ShelfFilter = "all" | "later" | "reading" | "new" | "done" | "expiring"

export interface Book {
  id: string
  title: string
  words: number
  content?: string
  format?: string
  progress?: number
  pos?: number
  expiresAt?: string
  updatedAt?: string
  lastReadAt?: string // "" until opened
  readLaterAt?: string // when marked to read later; "" = not
  savedPos?: number
  savedProgress?: number
  tokensIn?: number // what the AI model has read (afresh, and from its prompt cache) and written for it, in all
  tokensCached?: number
  tokensOut?: number
  [k: string]: unknown
}

export interface TocItem { id: string; text: string; level: number }

// onRetry: the banner offers Retry, which runs it. A pinned banner stays until
// the reader closes it (see showBanner).
export interface Banner { text: string; kind: "error" | "info"; settingsLink: boolean; onRetry?: () => void; pinned?: boolean }

export interface SelectionInfo { text: string; passage: string; rect: DOMRect }

export interface SourceOpen {
  book: Book | null
  append: boolean
  seq: number // a new opening resets the dialog's fields
}

export interface Clip { url: string; title: string; html: string; selection: string; host: string; words: number }

export interface HistoryItem {
  id: string
  bookId: string
  bookTitle: string
  selection: string
  question: string
  questions: number
  updatedAt: string
  live?: boolean
}

export interface AppState {
  lang: string
  config: ServerConfig
  me: User | null
  model: any
  prefs: Prefs
  books: Book[]
  booksLoaded: boolean
  known: Set<string>

  view: View
  returnTo: string // where "Back" on the settings page goes
  settingsAt: string // a heading to open Settings at
  rev: number

  railOpen: boolean // the sidebar on wide screens (this device's choice)
  shelfView: "grid" | "list" // how the shelf shows the texts (this device's choice)
  shelfFilter: ShelfFilter // which of the texts the shelf shows
  shelfQuery: string // …whose titles have this in them
  railSlid: boolean // narrower screens: the sidebar slid in over the page

  // reader
  book: Book | null
  toc: TocItem[]
  annotating: { shown: boolean; n: number }
  card: { idx: number; rev: number } | null
  fab: { info: SelectionInfo; docked: boolean } | null
  hint: { shown: boolean; leaving: boolean; touch: boolean }

  banner: Banner | null
  net: { mode: NetMode; title: string }
  deviceReading: Record<string, unknown>

  // dialogs
  source: SourceOpen | null

  // Ask AI sidebar
  drawer: "closed" | "open" | "closing"
  chatMode: "chat" | "history"
  chatRev: number
  liveAway: boolean // an answer is arriving out of sight
  hist: { scope: "book" | "all"; items: HistoryItem[] | null; status: string }

  // login
  loginError: string

  // #/clip
  clip: Clip | null
  clipWaited: boolean
}

export const DEFAULT_PREFS: Prefs = {
  level: "B1", lang: "en", readSize: "m", readWidth: "m", theme: "system",
  readFont: "sans", glossFont: "sans", hideWords: false, hidePhrases: false,
}

export const useApp = create<AppState>()(() => ({
  lang: getLang(),
  config: { levels: [], default_level: "B1", allow_fake: false },
  me: null,
  model: null,
  prefs: { ...DEFAULT_PREFS },
  books: [],
  booksLoaded: false,
  known: new Set(),

  view: "boot",
  returnTo: "#/",
  settingsAt: "",
  rev: 0,

  railOpen: (() => { try { return localStorage.getItem("lingolens.rail") !== "off" } catch { return true } })(),
  railSlid: false,
  shelfFilter: "all",
  shelfQuery: "",
  shelfView: (() => { try { return localStorage.getItem("lingolens.shelfView") === "list" ? "list" : "grid" } catch { return "grid" } })(),

  book: null,
  toc: [],
  annotating: { shown: false, n: 0 },
  card: null,
  fab: null,
  hint: { shown: false, leaving: false, touch: false },

  banner: null,
  net: { mode: "", title: "" },
  deviceReading: {},

  source: null,

  drawer: "closed",
  chatMode: "chat",
  chatRev: 0,
  liveAway: false,
  hist: { scope: "all", items: null, status: "" },

  loginError: "",

  clip: null,
  clipWaited: false,
}))

export const get = useApp.getState
export const set = useApp.setState

// Redraw what depends on objects changed in place.
export const bump = () => set((s) => ({ rev: s.rev + 1 }))
export const bumpChat = () => set((s) => ({ chatRev: s.chatRev + 1 }))

// A pinned banner (glosses that failed) stays until the reader closes it:
// the app's own hideBanner() leaves it, and a newer banner shows over it until
// that one goes.
let pinnedBanner: Banner | null = null

export function showBanner(text: string, kind: "error" | "info" = "error", { settingsLink = false, onRetry, pinned = false }: { settingsLink?: boolean; onRetry?: () => void; pinned?: boolean } = {}) {
  const banner = { text, kind, settingsLink, onRetry, pinned }
  if (pinned) pinnedBanner = banner
  set({ banner })
}

// byUser: the reader closed it (its X, or acting on it), which a pinned banner
// waits for.
export function hideBanner(byUser = false) {
  if (byUser && get().banner?.pinned) pinnedBanner = null
  set({ banner: pinnedBanner })
}

export const isTouch = () => matchMedia("(pointer: coarse)").matches
export const reduceMotion = () => matchMedia("(prefers-reduced-motion: reduce)").matches

// The reading level: the profile's, if the server still offers it.
export function getLevel(): string {
  const { config, prefs } = get()
  const ids = config.levels.map((l) => l.id)
  const v = prefs.level
  return ids.length && !ids.includes(v) ? config.default_level || "B1" : v
}
