import * as React from "react"
import { ListTree } from "lucide-react"
import { cn } from "@/lib/utils"
import { useApp, get, reduceMotion, type TocItem } from "@/app/store"
import { useT } from "@/app/hooks"
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover"

// Contents: the sections of a text, with the one being read marked as the
// reader scrolls. It floats beside the text whenever there's room to its right
// (saying so for a text without headings); otherwise a round button at the
// bottom right opens it over the page, for a text with headings.

const GAP = 40 // between the text and the list
const EDGE = 16 // between the list and the window's edge (or Ask AI)
const MIN_WIDTH = 160
const MAX_WIDTH = 260
const READ_LINE = 120 // a section is being read once its heading is above this line

export function Contents() {
  const t = useT()
  const view = useApp((s) => s.view)
  const toc = useApp((s) => s.toc)
  const hint = useApp((s) => s.hint.shown)
  const reading = view === "reader"
  const place = useRoomBeside(reading)
  const shown = reading && (!!place || toc.length > 0)
  const [current, pinCurrent] = useCurrentSection(shown ? toc : null)
  const [open, setOpen] = React.useState(false)
  const list = React.useRef<HTMLOListElement>(null)

  // The marked section stays in sight in a long list.
  React.useEffect(() => {
    const ol = list.current
    const a = ol?.querySelector<HTMLElement>("a[aria-current]")
    if (ol && a && !inView(ol, a)) ol.scrollTo({ top: centred(ol, a), behavior: reduceMotion() ? "auto" : "smooth" })
  }, [current, place])

  React.useEffect(() => { if (!shown || place) setOpen(false) }, [shown, place])

  if (!shown) return null

  const go = (id: string) => {
    setOpen(false)
    const h = document.getElementById(id)
    if (!h) return
    h.scrollIntoView({ block: "start" })
    pinCurrent(id)
  }
  const title = <p id="toc-title" className="m-0 mb-2 pl-4 text-[11.5px] font-semibold tracking-[.06em] text-muted-foreground uppercase">{t("toc.title")}</p>

  if (place) {
    return (
      <nav
        id="toc"
        data-mode="beside"
        aria-labelledby="toc-title"
        className="toc anim-fade fixed top-[calc(var(--bar)+var(--float-top)+32px)] z-20 flex max-h-[calc(100dvh-var(--bar)-var(--float-top)-56px)] flex-col"
        style={{ left: place.left, width: place.width }}
      >
        {title}
        {toc.length
          ? <SectionList toc={toc} current={current} onGo={go} listRef={list} className="min-h-0 flex-1" />
          : <p id="toc-none" className="m-0 border-l py-[5px] pl-3.5 text-[13px] leading-snug text-muted-foreground">{t("toc.none")}</p>}
      </nav>
    )
  }

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <button
          id="btn-toc"
          type="button"
          title={t("toc.title")}
          aria-label={t("toc.title")}
          className={cn(
            "toc-btn fixed right-4 bottom-[calc(20px+env(safe-area-inset-bottom))] z-20 grid size-11 place-items-center rounded-full border bg-card text-ink-2 shadow-(--elev-float) transition-[color,transform] outline-none hover:text-foreground focus-visible:ring-3 focus-visible:ring-ring/50 active:scale-95 aria-expanded:text-foreground",
            "sm:[body.chat-open_&]:right-[456px]", // beside the open sidebar
            hint && "max-sm:hidden", // the first-run hint spans the bottom of a phone
          )}
        >
          <ListTree className="size-5" strokeWidth={1.8} />
        </button>
      </PopoverTrigger>
      <PopoverContent
        id="toc-pop"
        side="top"
        align="end"
        sideOffset={10}
        collisionPadding={12}
        aria-labelledby="toc-title"
        className="w-[min(320px,calc(100vw-32px))] gap-0 rounded-2xl p-3 pt-3.5 shadow-(--elev-float)"
        onOpenAutoFocus={(e) => {
          e.preventDefault()
          const ol = list.current
          const a = ol?.querySelector<HTMLElement>("a[aria-current]") || ol?.querySelector<HTMLElement>("a")
          if (!ol || !a) return
          ol.scrollTop = centred(ol, a)
          a.focus({ preventScroll: true })
        }}
      >
        <nav aria-labelledby="toc-title">
          {title}
          <SectionList toc={toc} current={current} onGo={go} listRef={list} className="max-h-[min(60vh,480px)]" />
        </nav>
      </PopoverContent>
    </Popover>
  )
}

function SectionList({ toc, current, onGo, listRef, className }: {
  toc: TocItem[]
  current: string
  onGo: (id: string) => void
  listRef: React.Ref<HTMLOListElement>
  className?: string
}) {
  const top = Math.min(...toc.map((x) => x.level))
  return (
    <ol id="toc-list" ref={listRef} className={cn("toc-list relative m-0 list-none overflow-y-auto overscroll-contain border-l p-0", className)}>
      {toc.map((item) => {
        const depth = item.level - top
        return (
          <li key={item.id}>
            <a
              href={`#${item.id}`}
              data-target={item.id}
              aria-current={item.id === current ? "location" : undefined}
              className={cn(
                "-ml-px block rounded-r-md border-l-2 border-transparent py-[5px] pr-2 pl-3.5 text-[13.5px] leading-snug text-muted-foreground no-underline transition-colors outline-none hover:text-foreground focus-visible:bg-accent focus-visible:text-foreground pointer-coarse:py-2",
                "aria-[current=location]:border-(--thread) aria-[current=location]:font-medium aria-[current=location]:text-foreground",
                depth === 1 && "pl-6",
                depth >= 2 && "pl-9 text-[13px]",
              )}
              onClick={(e) => {
                e.preventDefault() // keep the #/read/… route in the address bar
                onGo(item.id)
              }}
            >
              {item.text}
            </a>
          </li>
        )
      })}
    </ol>
  )
}

const inView = (box: HTMLElement, el: HTMLElement) => {
  const b = box.getBoundingClientRect()
  const r = el.getBoundingClientRect()
  return r.top >= b.top && r.bottom <= b.bottom
}

// The scroll that puts el (a link in the list) in the middle of the list.
const centred = (ol: HTMLElement, el: HTMLElement) => el.offsetTop - (ol.clientHeight - el.offsetHeight) / 2

// Where the text goes, and where the list fits to the right of it, clear of
// the Ask AI sidebar (null when it doesn't). The text is centred in the
// window, as if the left sidebar weren't there, when it can be without coming
// closer to the sidebar than the page's margin; otherwise as near the centre
// as it can. The list goes beside it if there's room; otherwise, as on a
// documentation site, the text moves left to make room (centred between the
// page's left edge, or the left sidebar, and the list).
function useRoomBeside(reading: boolean) {
  const drawer = useApp((s) => s.drawer)
  const [place, setPlace] = React.useState<{ left: number; width: number } | null>(null)
  React.useLayoutEffect(() => {
    if (!reading) return
    const column = document.getElementById("reader-view")!
    const main = document.getElementById("main")!
    const measure = () => {
      // Measured from the page, not the text, which this moves.
      const m = main.getBoundingClientRect()
      const cs = getComputedStyle(main)
      const pad = parseFloat(cs.paddingLeft)
      const start = m.left + pad
      const end = m.right - parseFloat(cs.paddingRight)
      const width = Math.min(parseFloat(getComputedStyle(column).maxWidth) || column.offsetWidth, end - start)
      let edge = document.documentElement.clientWidth
      if (get().drawer === "open" && edge >= 640) edge -= Math.min(440, edge)

      // The page from the window's left edge, with its margins: its middle.
      const centred = Math.min(Math.max(start, (pad + end - width) / 2), end - width)
      let left = centred
      let next: { left: number; width: number } | null = null
      const room = Math.floor(edge - (centred + width) - GAP - EDGE)
      if (room >= MIN_WIDTH) {
        next = { left: Math.round(centred + width + GAP), width: Math.min(room, MAX_WIDTH) }
      } else {
        const most = Math.floor(edge - start - width - GAP - EDGE)
        if (most >= MIN_WIDTH) {
          const w = Math.min(most, MAX_WIDTH)
          const listLeft = edge - EDGE - w
          next = { left: Math.round(listLeft), width: w }
          left = start + Math.max(0, (listLeft - GAP - start - width) / 2)
        }
      }
      column.style.marginLeft = `${Math.round(left - start)}px`
      document.body.style.setProperty("--text-mid", `${Math.round(left + width / 2)}px`)
      setPlace((p) => (p?.left === next?.left && p?.width === next?.width ? p : next))
    }
    measure()
    // The page changes with the window, the reading width, and the sidebars
    // (which make room for themselves on wide screens).
    const ro = new ResizeObserver(measure)
    ro.observe(column)
    ro.observe(main)
    window.addEventListener("resize", measure)
    return () => {
      ro.disconnect()
      window.removeEventListener("resize", measure)
      column.style.marginLeft = ""
      document.body.style.removeProperty("--text-mid")
    }
  }, [reading, drawer])
  return reading ? place : null
}

// The section being read: the last heading above the reading line, or at the
// end of the text, the last one in the top half of the screen. A section just
// jumped to stays marked until the page moves.
function useCurrentSection(toc: TocItem[] | null): [string, (id: string) => void] {
  const [current, setCurrent] = React.useState("")
  const pinned = React.useRef<{ id: string; y: number } | null>(null)
  React.useEffect(() => {
    if (!toc) return
    let frame = 0
    const update = () => {
      frame = 0
      const p = pinned.current
      if (p && Math.abs(window.scrollY - p.y) < 2) { setCurrent(p.id); return }
      pinned.current = null
      const end = window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 2
      const line = end ? window.innerHeight / 2 : READ_LINE
      let id = ""
      for (const item of toc) {
        const h = document.getElementById(item.id)
        if (!h) continue
        if (h.getBoundingClientRect().top >= line) break
        id = item.id
      }
      setCurrent(id)
    }
    const later = () => { if (!frame) frame = requestAnimationFrame(update) }
    update()
    window.addEventListener("scroll", later, { passive: true })
    window.addEventListener("resize", later)
    return () => {
      cancelAnimationFrame(frame)
      window.removeEventListener("scroll", later)
      window.removeEventListener("resize", later)
    }
  }, [toc])
  const pin = React.useCallback((id: string) => {
    pinned.current = { id, y: window.scrollY }
    setCurrent(id)
  }, [])
  return [current, pin]
}
