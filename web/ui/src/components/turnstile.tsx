import * as React from "react"
import { useT } from "@/app/hooks"

// Cloudflare Turnstile ("verify you are human"), shown on the sign-in page when
// the server has a site key, and in Settings → Server to check new keys.
// Cloudflare's script loads only then, from challenges.cloudflare.com, and
// only once.

interface TurnstileAPI {
  render(el: HTMLElement, opts: Record<string, unknown>): string
  reset(id: string): void
  remove(id: string): void
}

declare global {
  interface Window { turnstile?: TurnstileAPI }
}

const SCRIPT = "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit"
let loading: Promise<TurnstileAPI> | null = null

function loadTurnstile(): Promise<TurnstileAPI> {
  if (window.turnstile) return Promise.resolve(window.turnstile)
  loading ??= new Promise((resolve, reject) => {
    const s = document.createElement("script")
    s.src = SCRIPT
    s.async = true
    s.onload = () => (window.turnstile ? resolve(window.turnstile) : reject(new Error("turnstile")))
    s.onerror = () => {
      loading = null // try again next time
      s.remove()
      reject(new Error("turnstile"))
    }
    document.head.appendChild(s)
  })
  return loading
}

// The widget. onToken gets each token it issues, and "" when it has none (not
// yet, expired, failed). A token is good for one try: a new `attempt` resets
// the widget for the next one.
export function Turnstile({ id = "login-turnstile", siteKey, lang, attempt, onToken }: {
  id?: string
  siteKey: string
  lang: string
  attempt: number
  onToken: (token: string) => void
}) {
  const t = useT()
  const box = React.useRef<HTMLDivElement>(null)
  const widget = React.useRef<{ api: TurnstileAPI; id: string } | null>(null)
  const report = React.useRef(onToken)
  report.current = onToken
  const [failed, setFailed] = React.useState(false)

  React.useEffect(() => {
    let cancelled = false
    setFailed(false)
    loadTurnstile().then((api) => {
      if (cancelled || !box.current) return
      const id = api.render(box.current, {
        sitekey: siteKey,
        theme: "auto",
        size: "flexible",
        language: lang === "zh" ? "zh-cn" : "en",
        callback: (token: string) => report.current(token),
        "expired-callback": () => report.current(""),
        "timeout-callback": () => report.current(""),
        "error-callback": () => { report.current("") },
      })
      widget.current = { api, id }
    }).catch(() => { if (!cancelled) setFailed(true) })
    return () => {
      cancelled = true
      if (widget.current) widget.current.api.remove(widget.current.id)
      widget.current = null
      report.current("")
    }
  }, [siteKey, lang])

  React.useEffect(() => {
    if (attempt === 0 || !widget.current) return
    widget.current.api.reset(widget.current.id)
    report.current("")
  }, [attempt])

  return (
    <div className="mt-4 min-h-[65px]">
      <div id={id} ref={box} />
      {failed && <p className="m-0 text-[13px] text-destructive">{t("login.verifyLoad")}</p>}
    </div>
  )
}
