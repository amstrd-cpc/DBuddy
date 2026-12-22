package main

import (
	"embed"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"dbuddy/internal/core"
)

//go:embed all:frontend/dist
var assets embed.FS

// window icon when the exe has no icon resource (normally build/windows/icon.ico is in it)
//
//go:embed assets/appicon.png
var appIcon []byte

func main() {
	dir := core.DataDir()
	// a -H windowsgui build has no console, so log to a file
	if f, err := os.OpenFile(filepath.Join(dir, "app.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(io.MultiWriter(f, os.Stderr))
	}

	c, err := core.New()
	if err != nil {
		log.Fatalf("database: %v", err)
	}
	c.YT.Start()           // yt-dlp is fetched at startup, not on the first search
	c.Xfer.Start()         // brings finished slskd downloads to this computer
	c.Lists.Start()        // Soulseek lookups for "Download all" in playlists
	c.Recs.Start()         // recommendation engine
	c.CosinePoller.Start() // follows links sent to cosine.club for analysis
	c.Bandcamp.AutoSync()  // background Bandcamp sync, when Bandcamp was synced before
	c.Slskd.Start()        // built-in Soulseek client, when chosen in Settings
	defer c.Slskd.Stop()

	api := c.Handler()
	var app *application.App
	c.OpenURL = func(u string) error { return app.Browser.OpenURL(u) }
	bc := &bandcampWindow{core: c}

	app = application.New(application.Options{
		Name:        "DBuddy",
		Icon:        appIcon,
		Description: "Digging companion: recommendations, playlists, Soulseek",
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
			Middleware: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, "/api/") {
						api.ServeHTTP(w, r)
						return
					}
					next.ServeHTTP(w, r)
				})
			},
		},
		// messages from bandcamp.com pages in the background window (see core/bandcamp.go)
		RawMessageHandler: func(win application.Window, message string, origin *application.OriginInfo) {
			payload, ok := core.BandcampMessage(message)
			if !ok || origin == nil || win.Name() != bandcampWindowName || !c.Bandcamp.IsAllowedOrigin(origin.Origin) {
				return
			}
			go c.Bandcamp.Handle(payload)
		},
		Windows: application.WindowsOptions{
			// localStorage, YouTube cookies and the Bandcamp session live next to the other data
			WebviewUserDataPath: filepath.Join(dir, "webview"),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})
	bc.app = app

	// Frameless window: the UI draws its own title bar. If that misbehaves,
	// Settings has "Use the system window frame" (applies after a restart).
	mainWin := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:      "main",
		Title:     "DBuddy",
		Width:     1400,
		Height:    900,
		MinWidth:  1000,
		MinHeight: 640,
		// macOS: our title bar under the system's traffic lights; elsewhere frameless unless the user asked for the system frame
		Frameless: runtime.GOOS != "darwin" && c.DB.Cfg("native_frame") != "1",
		Mac: application.MacWindow{
			TitleBar: application.MacTitleBarHidden,
		},
		BackgroundColour: application.NewRGB(201, 207, 195),
		URL:              "/",
	})
	c.WindowAction = func(a string) {
		switch a {
		case "minimise":
			mainWin.Minimise()
		case "maximise":
			mainWin.ToggleMaximise()
		case "close":
			mainWin.Close()
		}
	}

	c.PickFolder = func(title string) (string, error) {
		return app.Dialog.OpenFile().
			CanChooseDirectories(true).
			CanChooseFiles(false).
			CanCreateDirectories(true).
			SetTitle(title).
			AttachToWindow(mainWin).
			PromptForSingleSelection()
	}

	c.Bandcamp.SetWindowFactory(bc.create)
	// closing the main window really closes the background window too, otherwise the app would not exit
	mainWin.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { bc.quit() })

	if err := app.Run(); err != nil {
		c.Slskd.Stop()
		log.Fatal(err)
	}
}

const bandcampWindowName = "bandcamp"

// bandcampWindow is the background bandcamp.com window behind core.BandcampAgent.
// It is created hidden on the first Bandcamp task and then stays alive: closing it only
// hides it, so a sign-in survives and later tasks run without showing anything.
type bandcampWindow struct {
	app      *application.App
	core     *core.Core
	mu       sync.Mutex
	w        *application.WebviewWindow
	ready    bool
	quitting atomic.Bool
}

func (b *bandcampWindow) create() core.BCWindow {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.w != nil {
		return b
	}
	// Our own page loads first: it marks the window ready for ExecJS; the agent then
	// navigates to the page each task needs.
	w := b.app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:   bandcampWindowName,
		Title:  "Bandcamp for DBuddy",
		Width:  980,
		Height: 780,
		URL:    "/bclaunch.html",
		Hidden: true,
	})
	w.OnWindowEvent(events.Windows.WebViewNavigationCompleted, func(*application.WindowEvent) {
		b.mu.Lock()
		first := !b.ready
		b.ready = true
		b.mu.Unlock()
		if first {
			b.core.Bandcamp.WindowReady()
			return
		}
		b.core.Bandcamp.OnNavigated()
	})
	w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if b.quitting.Load() {
			return
		}
		e.Cancel()
		go func() {
			w.Hide()
			b.core.Bandcamp.UserClosed()
		}()
	})
	b.w = w
	return b
}

func (b *bandcampWindow) win() *application.WebviewWindow {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.w
}

func (b *bandcampWindow) Navigate(u string) {
	if w := b.win(); w != nil {
		w.SetURL(u)
	}
}

func (b *bandcampWindow) Exec(js string) {
	if w := b.win(); w != nil {
		w.ExecJS(js)
	}
}

func (b *bandcampWindow) Show() {
	if w := b.win(); w != nil {
		w.Show()
		w.Focus()
	}
}

func (b *bandcampWindow) Hide() {
	if w := b.win(); w != nil {
		w.Hide()
	}
}

func (b *bandcampWindow) quit() {
	b.quitting.Store(true)
	b.mu.Lock()
	w := b.w
	b.w = nil
	b.mu.Unlock()
	b.core.Bandcamp.WindowGone()
	if w != nil {
		w.Close()
	}
}
