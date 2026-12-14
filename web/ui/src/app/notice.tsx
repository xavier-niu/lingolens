// A short notice under the header that goes away on its own ("This text was
// updated", "Ask AI has answered"), or a sticky one that stays until closed
// (glosses that failed), shown with sonner. `action` adds a button:
// { label, run }; `icon` is "update", "spark" (Ask AI) or "error" (something
// failed, such as glosses). It stays while the pointer is on it.
import { toast } from "sonner"
import { AlertCircle, CircleCheck, RefreshCw, X } from "lucide-react"
import { SparkIcon } from "@/components/icons"
import { t } from "@/lib/i18n.js"

let current: string | number | null = null
let seq = 0

// `sticky` names a toast that stays until the reader closes it (it gets a close
// button, and acting on it closes it too): hideToast() and newer toasts leave
// it (it shows again once they go), and showing it again by the same name
// replaces it. Glosses that failed use one.
export function showToast(text: string, { action = null as null | { label: string; run: () => void }, ms = 6000, icon = "update", sticky = "" } = {}) {
  let id: string
  if (sticky) {
    id = `sticky-${sticky}`
  } else {
    hideToast()
    id = `notice-${++seq}`
    current = id
  }
  const close = () => (sticky ? toast.dismiss(id) : hideToast())
  toast.custom(() => (
    <div
      id={sticky ? `toast-${sticky}` : "toast"}
      role="status"
      data-toast="true"
      className="pointer-events-auto mx-auto flex min-h-10 max-w-[calc(100vw-32px)] items-center gap-2.5 rounded-full bg-primary py-1.5 pr-1.5 pl-3.5 text-[13.5px] leading-snug text-primary-foreground shadow-(--elev-float) has-[.toast-btn]:pr-1.5 not-has-[.toast-btn]:pr-4"
    >
      {icon === "spark"
        ? <SparkIcon className="toast-icon spark size-[15px] fill-current opacity-85" />
        : icon === "done"
        ? <CircleCheck className="toast-icon size-[15px] shrink-0 opacity-85" strokeWidth={2.2} data-icon="done" aria-hidden />
        : icon === "error"
        ? <AlertCircle className="toast-icon size-[15px] shrink-0 opacity-85" strokeWidth={2.2} data-icon="error" aria-hidden />
        : <RefreshCw className="toast-icon size-[15px] shrink-0 opacity-85" strokeWidth={2.2} data-icon="update" aria-hidden />}
      <span className="toast-text min-w-0" {...(sticky ? {} : { id: "toast-text" })}>{text}</span>
      {action && (
        <button
          type="button"
          {...(sticky ? {} : { id: "toast-action" })}
          className="toast-btn toast-action h-7 shrink-0 rounded-full bg-primary-foreground/15 px-3 font-semibold transition-colors hover:bg-primary-foreground/25 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
          onClick={() => { close(); action.run() }}
        >
          {action.label}
        </button>
      )}
      {sticky && (
        <button
          type="button"
          aria-label={t("btn.close")}
          title={t("btn.close")}
          className="toast-btn toast-close grid size-7 shrink-0 place-items-center rounded-full transition-colors hover:bg-primary-foreground/15 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
          onClick={close}
        >
          <X className="size-4" strokeWidth={2.2} />
        </button>
      )}
    </div>
  ), {
    id,
    duration: sticky ? Infinity : action ? Math.max(ms, 9000) : ms,
    unstyled: true,
    onAutoClose: () => { if (current === id) current = null },
  })
}

export function hideToast() {
  if (current !== null) toast.dismiss(current)
  current = null
}

// dismissToast closes a sticky toast, by its name.
export function dismissToast(sticky: string) {
  toast.dismiss(`sticky-${sticky}`)
}
