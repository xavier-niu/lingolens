import * as React from "react"
import { get, isTouch, useApp } from "@/app/store"
import { useT } from "@/app/hooks"
import { init } from "@/app/session"
import { startReadingClock, noteInput, noteScroll } from "@/app/progress"
import { annotatingBusy, closeCard, hideFab, maybeShowFab, updateProgress } from "@/app/engine"
import { closeChat } from "@/app/chat"
import { receiveClip } from "@/app/clip"
import { Header } from "@/components/header"
import { Banner } from "@/components/banner"
import { ChatPanel, useChatDismiss } from "@/components/chat-panel"
import { SourceDialog } from "@/components/source-dialog"
import { Contents } from "@/components/contents"
import { ReaderTools } from "@/components/reader-tools"
import { Sidebar } from "@/components/sidebar"
import { useBare } from "@/app/rail"
import { ConfirmHost } from "@/components/confirm"
import { SparkGradient } from "@/components/icons"
import { Toaster } from "@/components/ui/sonner"
import { LoginView } from "@/views/login-view"
import { LibraryView } from "@/views/library-view"
import { ReaderView, WordCard, AskFab, Hint, useCardDismiss } from "@/views/reader-view"
import { SettingsView } from "@/views/settings-view"
import { ClipView } from "@/views/clip-view"

let started = false

export function App() {
  const t = useT()
  const fabPressedAt = React.useRef(0)
  const bare = useBare()
  useCardDismiss()
  useChatDismiss()
  useSelectionWatch(fabPressedAt)
  useReadingInput()
  useEscape()

  // Start once the page is drawn: the reading engine needs #article.
  React.useEffect(() => {
    if (started) return
    started = true
    window.addEventListener("message", receiveClip)
    startReadingClock()
    init()
  }, [])

  return (
    <>
      <SparkGradient />
      <a
        className="skip-link fixed top-[-48px] left-3 z-[100] rounded-md bg-primary px-3.5 py-2 font-semibold text-primary-foreground no-underline focus-visible:top-3"
        href="#main"
        // Routes live in the #hash: move focus to the page without changing it.
        onClick={(e) => {
          e.preventDefault()
          const main = document.getElementById("main")!
          main.tabIndex = -1
          main.focus()
        }}
      >
        {t("a11y.skip")}
      </a>
      <Header />
      <Sidebar />
      <div className="banner-slot">
        <Banner />
      </div>
      <main id="main" className="px-[clamp(16px,4vw,32px)] pb-24 in-data-[view=login]:p-0">
        <LoginView />
        <LibraryView />
        <ReaderView />
        <SettingsView />
        <ClipView />
      </main>
      <ReaderTools />
      <Contents />
      <WordCard />
      <AskFab pressedAt={fabPressedAt} />
      <Hint />
      <ChatPanel />
      <SourceDialog />
      <ConfirmHost />
      <AppToaster bare={bare} />
    </>
  )
}

// Selecting text in the article offers Ask AI. Touch devices select by
// long-press and handles, with no mouseup: the button shows once the selection
// has settled.
function useSelectionWatch(pressedAt: React.RefObject<number>) {
  React.useEffect(() => {
    let timer = 0
    const up = (e: MouseEvent) => {
      if ((e.target as Element).closest?.("#ask-fab, #card, #chat")) return
      setTimeout(maybeShowFab, 0)
    }
    const key = (e: KeyboardEvent) => { if (e.shiftKey) maybeShowFab() }
    const change = () => {
      const sel = window.getSelection()
      clearTimeout(timer)
      // A tap on the button can clear the selection before its click arrives.
      if (!sel || sel.isCollapsed) { if (Date.now() - pressedAt.current > 800) hideFab() }
      else if (isTouch()) timer = window.setTimeout(maybeShowFab, 400)
    }
    document.addEventListener("mouseup", up)
    document.addEventListener("keyup", key)
    document.addEventListener("selectionchange", change)
    return () => {
      document.removeEventListener("mouseup", up)
      document.removeEventListener("keyup", key)
      document.removeEventListener("selectionchange", change)
    }
  }, [pressedAt])
}

// Reading progress counts only while someone is there: scrolling, moving the
// pointer, typing. Scrolling also brings the paragraphs on screen forward.
function useReadingInput() {
  React.useEffect(() => {
    const scroll = () => {
      noteScroll()
      if (annotatingBusy()) updateProgress()
    }
    window.addEventListener("scroll", scroll, { passive: true })
    for (const type of ["pointermove", "pointerdown", "keydown"]) window.addEventListener(type, noteInput, { passive: true })
    return () => {
      window.removeEventListener("scroll", scroll)
      for (const type of ["pointermove", "pointerdown", "keydown"]) window.removeEventListener(type, noteInput)
    }
  }, [])
}

// Escape closes the word card, else the Ask AI sidebar (menus and dialogs
// close themselves).
function useEscape() {
  React.useEffect(() => {
    const down = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return
      if (get().card) { closeCard(); return }
      if (document.querySelector("[data-radix-popper-content-wrapper], [role=dialog][data-state=open], [role=alertdialog][data-state=open]")) return
      if (get().drawer === "open") closeChat()
    }
    document.addEventListener("keydown", down)
    return () => document.removeEventListener("keydown", down)
  }, [])
}

// Notices go at the top, or just below the banner while it's on screen, so
// neither covers the other.
function AppToaster({ bare }: { bare: boolean }) {
  const banner = useApp((s) => s.banner)
  const [below, setBelow] = React.useState(0)
  React.useEffect(() => {
    const update = () => {
      const el = document.getElementById("banner")
      setBelow(el ? Math.round(el.getBoundingClientRect().bottom) + 8 : 0)
    }
    update()
    const settled = setTimeout(update, 350) // once the banner has risen into place
    addEventListener("scroll", update, { passive: true })
    addEventListener("resize", update)
    return () => {
      clearTimeout(settled)
      removeEventListener("scroll", update)
      removeEventListener("resize", update)
    }
  }, [banner])
  return (
    <Toaster
      position="top-center"
      offset={{ top: Math.max(bare ? 16 : 68, below) }}
      mobileOffset={{ top: Math.max(60, below), left: 16, right: 16 }}
      visibleToasts={1}
      className="lingolens-toaster"
    />
  )
}
