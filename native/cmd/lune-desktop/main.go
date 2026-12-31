//go:build mygo_nowebview

package main

import (
	"flag"
	"log"
	"path/filepath"

	"github.com/afterlune/lune/native/internal/platform"
	"github.com/afterlune/lune/native/internal/workbench"
	"github.com/egoist/mygo"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	"github.com/egoist/mygo/ui"
)

var version = "dev"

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
	mygo.App.WhenReady(func() {
		resources, _ := mygo.App.Path(mygo.PathResources)
		bundle, err := platform.Locate(resources)
		if err != nil {
			log.Fatal(err)
		}
		app := workbench.New(bundle, version, dir)
		app.Prepare()
		win := mygo.NewWindow(mygo.WindowOptions{
			Title: "Lune", Width: 1340, Height: 860, MinWidth: 760, MinHeight: 520,
			Content: ui.View(app.View),
		})
		app.Bind(win)
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
