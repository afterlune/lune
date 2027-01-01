//go:build mygo_nowebview

package main

import (
	"context"
	"flag"
	"github.com/afterlune/lune/app/local"
	"log"
	"path/filepath"

	"github.com/afterlune/lune/desktop/internal/platform"
	"github.com/afterlune/lune/desktop/internal/workbench"
	"github.com/egoist/mygo"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	"github.com/egoist/mygo/ui"
)

func main() {
	workspace := flag.String("workspace", "", "open a local workspace")
	flag.Parse()
	var dir string
	if *workspace != "" {
		abs, err := filepath.Abs(*workspace)
		if err != nil {
			log.Fatal(err)
		}
		dir = abs
	}
	mygo.App.SetName("Lune")
	if dir := platform.Directory(); dir != "" {
		mygo.App.SetPath(mygo.PathUserData, dir)
	}
	mygo.App.SetLanguages("en", "zh-Hans")
	mygo.App.OnWindowAllClosed(mygo.App.Quit)
	var host *local.Host
	mygo.App.WhenReady(func() {
		version := mygo.App.Version()
		if version == "" {
			version = "dev"
		}
		bundle, err := platform.Locate()
		if err != nil {
			log.Fatal(err)
		}
		host, err = local.Open(bundle.Sandbox, bundle.Engram)
		if err != nil {
			log.Fatal(err)
		}
		bundle.Core = host
		app := workbench.New(bundle, version, dir)
		app.Prepare()
		win := mygo.NewWindow(mygo.WindowOptions{
			Title: "Lune", TitleBarStyle: mygo.TitleBarHidden, HideWindowButtons: true, TitleBarHeight: 34, Width: 1440, Height: 960, MinWidth: 980, MinHeight: 680,
			Content: ui.View(app.View),
		})
		app.Bind(win)
	})
	err := mygo.App.Run()
	if host != nil {
		if closeErr := host.Close(context.Background()); closeErr != nil {
			log.Print(closeErr)
		}
	}
	if err != nil {
		log.Fatal(err)
	}
}
