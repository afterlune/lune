package workbench

import (
	"encoding/json"
	"errors"
	"maps"

	"github.com/afterlune/lune/desktop/internal/client"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

// The service redacts saved keys. Drafts can additionally hold a newly
// entered provider key and MCP environment values awaiting the first save.
func (d *configEditor) publicDocument() client.Params {
	doc := maps.Clone(d.doc)
	delete(doc, "mcpServers")
	models := maps.Clone(object(doc, "models"))
	providers := client.Params{}
	for id := range d.providers {
		provider := maps.Clone(object(d.providers, id))
		delete(provider, "apiKey")
		providers[id] = provider
	}
	models["providers"] = providers
	doc["models"] = models
	return doc
}

func (d *configEditor) editDocument(text string) error {
	var doc client.Params
	if json.Unmarshal([]byte(text), &doc) != nil || doc == nil {
		return errors.New(tr("Enter a JSON object."))
	}
	if _, ok := doc["mcpServers"]; ok {
		return errors.New(tr("Use the MCP server editor for server settings."))
	}
	providers := object(object(doc, "models"), "providers")
	for id := range providers {
		item := object(providers, id)
		if _, ok := item["apiKey"]; ok {
			return errors.New(tr("Enter API keys in the provider editor."))
		}
		old := object(d.providers, id)
		if key, ok := old["apiKey"]; ok {
			if value(old, "baseURL") != value(item, "baseURL") || value(old, "protocol") != value(item, "protocol") || value(old, "apiKeyEnv") != value(item, "apiKeyEnv") {
				return errors.New(tr("Use the provider editor to change endpoints with pending credentials."))
			}
			item["apiKey"] = key
		}
	}
	if servers, ok := d.doc["mcpServers"]; ok {
		doc["mcpServers"] = servers
	}
	d.doc = doc
	models := section(doc, "models")
	d.providers = section(models, "providers")
	d.profiles = section(models, "profiles")
	return nil
}

func (d *configEditor) advanced() {
	data, err := json.MarshalIndent(d.publicDocument(), "", "  ")
	if err != nil {
		d.w.task.errorText.Set(err.Error())
		return
	}
	input := ui.NewSignal(string(data))
	d.w.show(tr("Advanced JSON editor"), 720, func() {
		ui.Text(tr("Keys and MCP servers are managed in their own forms.")).Style(muted)
		ui.TextArea(input).Label("JSON").Style(s.Height(320), s.FontSize(13)).Focus()
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Back")).OnClick(d.open)
			ui.PrimaryButton(tr("Save JSON")).OnClick(func() {
				if err := d.editDocument(input.Peek()); err != nil {
					d.w.task.errorText.Set(err.Error())
					return
				}
				d.save(false)
			})
		})
	})
}
