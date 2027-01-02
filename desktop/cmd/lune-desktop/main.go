//go:build mygo_nowebview

package main

import (
	"context"
	"flag"
	"log"
	"path/filepath"
	"sync"

	"github.com/afterlune/lune/app/local"
	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/workbench"
	"github.com/egoist/mygo"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	"github.com/egoist/mygo/ui"
)

func main() {
	workspace := flag.String("workspace", "", "open a local workspace")
	flag.Parse()
	if err := platform.StartAppImage(); err != nil {
		log.Fatal(err)
	}
	var dir string
	if *workspace != "" {
		abs, err := filepath.Abs(*workspace)
		if err != nil {
			log.Fatal(err)
		}
		dir = abs
	}
	bundle, err := platform.Locate()
	if err != nil {
		log.Fatal(err)
	}
	// The shared settings database and encrypted desktop store are independent.
	// Overlap their first durable writes with native window system startup.
	var opening sync.WaitGroup
	var private *platform.PrivateStore
	var hostErr error
	opening.Go(func() { private, _ = platform.OpenPrivate(platform.Directory()) })
	opening.Go(func() { bundle.Core, hostErr = local.Open(bundle.Sandbox, bundle.Engram) })
	mygo.App.SetName("Lune")
	if dir := platform.Directory(); dir != "" {
		mygo.App.SetPath(mygo.PathUserData, dir)
	}
	mygo.App.SetLanguages("en", "zh-Hans")
	mygo.App.OnWindowAllClosed(mygo.App.Quit)
	mygo.App.WhenReady(func() {
		version := mygo.App.Version()
		if version == "" {
			version = "dev"
		}
		// Window creation can run while storage opens. Both binding and
		// the first paint must see the same fully initialized workbench.
		ready := sync.OnceValue(func() *workbench.Window {
			opening.Wait()
			if hostErr != nil {
				log.Fatal(hostErr)
			}
			app := workbench.New(bundle, version, dir)
			app.Prepare(private)
			private = nil // the window owns it now
			return app
		})
		win := mygo.NewWindow(mygo.WindowOptions{
			Title: "Lune", TitleBarStyle: mygo.TitleBarHidden, HideWindowButtons: true, TitleBarHeight: 34, Width: 1440, Height: 960, MinWidth: 980, MinHeight: 680,
			Content: ui.View(func() { ready().View() }),
		})
		ready().Bind(win)
	})
	err = mygo.App.Run()
	opening.Wait()
	if private != nil {
		_ = private.Close()
	}
	if bundle.Core != nil {
		if closeErr := bundle.Core.Close(context.Background()); closeErr != nil {
			log.Print(closeErr)
		}
	}
	if err != nil {
		log.Fatal(err)
	}
}
