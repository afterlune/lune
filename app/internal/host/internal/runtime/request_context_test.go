package runtime

import (
	publicmodel "github.com/afterlune/lune/app/internal/host/model"
	"strings"
)

func requestHostText(request publicmodel.ModelRequest) string {
	var parts []string
	for _, item := range request.Input.Items {
		if msg, ok := item.(publicmodel.InputMessage); ok && msg.Content.Text != nil {
			parts = append(parts, *msg.Content.Text)
		}
	}
	return strings.Join(parts, "\n")
}
