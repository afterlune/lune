# Lune

[简体中文](README_CN.md)

## In your terminal

Ask Lune where to start in a new project. See what it reads and where it suggests looking next.

[![Lune terminal showing a file read and a suggested starting point](docs/images/lune-tui.png)](docs/images/lune-tui.png)

## In your browser

Open the project in the Web workspace to browse conversations and read the file alongside the reply.

[![Lune Web with the conversation in the center and a preview of README.md on the right](docs/images/lune-web.png)](docs/images/lune-web.png)

## What Lune does

Lune is a coding agent that can read and edit files and run commands in your project. When a tool needs approval, you can close Lune and come back to the same request later.

## Use Core from Go

Lune Core brings the same agent runtime to your Go program. This example opens the current directory, starts a session, and prints the answer. Add `github.com/afterlune/lune/core` to your Go module and put your model settings in the project's [config.json](core/config.example.json).

```go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"

	"github.com/afterlune/lune/core"
	"github.com/afterlune/lune/core/model"
)

func main() {
	ctx := context.Background()
	agent, err := core.New(core.Config{Workspace: "."})
	if err != nil {
		log.Fatal(err)
	}
	defer agent.Close(ctx)

	session, err := agent.CreateSession(ctx, nil)
	if err != nil {
		log.Fatal(err)
	}
	input, err := core.NewTaskInput("Read README.md and tell me where to start.")
	if err != nil {
		log.Fatal(err)
	}
	result, err := agent.RunTask(ctx, core.TaskRequest{SessionID: session.ID, Input: input})
	if err != nil {
		log.Fatal(err)
	}
	if result.Status != core.TaskCompleted {
		log.Fatalf("task ended with status %s", result.Status)
	}

	var reply model.ModelResponse
	if err := json.Unmarshal(result.Response, &reply); err != nil {
		log.Fatal(err)
	}
	for _, item := range reply.Output {
		if message, ok := item.(model.OutputMessage); ok {
			for _, part := range message.Content {
				if text, ok := part.(model.OutputText); ok {
					fmt.Println(text.Text)
				}
			}
		}
	}
}
```

## Documentation

- [Install and configure Lune](docs/quickstart.md)
- [Terminal controls](TUI.md) · [Web and desktop](docs/desktop-web.md)
- [Embed Core and register your own tools](core/docs/host-integration.md) · [Runtime API](core/docs/runtime-protocol-v1.md)
- [All documentation](docs/README.md) · [Apache 2.0](LICENSE)
