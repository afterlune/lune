package workbench

import (
	"context"
	"strings"

	"github.com/afterlune/lune/native/internal/client"
	"github.com/afterlune/lune/native/internal/platform"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
)

func (w *Window) reloadProfiles() {
	items, err := w.remoteProfiles.List()
	if err != nil {
		w.notice.Set(err.Error())
		return
	}
	w.remotes = items
}

func (w *Window) profileFor(endpoint string) platform.Remote {
	for _, r := range w.remotes {
		if r.Address == endpoint {
			return r
		}
	}
	return platform.Remote{}
}

func (w *Window) remoteMenu(m *ui.Menu) {
	m.Item(tr("Add remote…")).OnClick(func() { w.remoteForm(platform.Remote{}, false) })
	for _, r := range w.remotes {
		label := r.Name
		if label == "" {
			label = r.Address
		}
		m.Submenu(label, func(m *ui.Menu) {
			m.Item(tr("Connect")).Subtitle(r.Address).OnClick(func() { w.remoteForm(r, true) })
			m.Item(tr("Edit…")).OnClick(func() { w.remoteForm(r, false) })
			m.Item(tr("Forget…")).Danger().OnClick(func() {
				w.confirm(tr("Forget remote"), r.Address+tr("\nThe saved connection and its system credential will be removed."), tr("Forget"), func() {
					profiles := w.remoteProfiles
					go func() {
						err := profiles.Delete(r)
						w.post(w.life, func() {
							if err != nil {
								w.notice.Set(err.Error())
								return
							}
							delete(w.credentials, r.Address)
							w.reloadProfiles()
							if w.target.endpoint == r.Address {
								w.leave()
							}
						})
					}()
				})
			})
		})
	}
}

func (w *Window) remoteForm(old platform.Remote, connectNow bool) {
	name, address, secret := ui.NewSignal(old.Name), ui.NewSignal(old.Address), ui.NewSignal("")
	remember, busy := ui.NewSignal(old.Remember), ui.NewSignal(false)
	connect := func() {
		if busy.Peek() {
			return
		}
		addr, err := platform.Address(address.Peek())
		if err != nil {
			w.task.errorText.Set(err.Error())
			return
		}
		profile := w.profileFor(addr)
		profile.Name = strings.TrimSpace(name.Peek())
		saved := profile.Remember
		profile.Address, profile.Remember = addr, remember.Peek()
		credential := secret.Peek()
		if credential == "" && addr == old.Address {
			credential = w.credentials[addr]
		}
		profiles, form := w.remoteProfiles, w.dialog.Peek()
		busy.Set(true)
		w.task.errorText.Set("")
		go func() {
			if credential == "" && saved && addr == old.Address {
				b, err := profiles.Vault.Get(addr)
				if err == nil {
					credential = string(b)
				}
				clear(b)
			}
			fail := func(reason string) {
				w.post(w.life, func() {
					if w.dialog.Peek() == form {
						busy.Set(false)
						w.task.errorText.Set(reason)
					}
				})
			}
			if strings.TrimSpace(credential) == "" {
				fail(tr("Enter an access token. Stored credentials are not available."))
				return
			}
			// Check the endpoint before replacing a working credential or closing the
			// current workspace. This connection never takes ownership of a task.
			ctx, cancel := context.WithCancel(w.life)
			defer cancel()
			probe, err := client.DialRemote(ctx, addr, credential, w.version)
			if err != nil {
				fail(err.Error())
				return
			}
			probe.Close()
			w.post(w.life, func() {
				if w.dialog.Peek() != form {
					return
				}
				secret.Set("")
				w.credentials[addr] = credential
				go func() {
					err := profiles.Save(profile, []byte(credential))
					w.post(w.life, func() {
						w.reloadProfiles()
						if w.dialog.Peek() != form {
							return
						}
						w.connect(target{name: profile.Name, endpoint: addr, token: credential})
						if err != nil {
							w.credentialWarning.Set(tr("Connection not saved · this token is in memory only. Check system credential storage."))
						}
					})
				}()
			})
		}()
	}
	w.show(tr("Remote service"), 510, func() {
		ui.TextInput(name).Placeholder(tr("Name")).Label(tr("Connection name")).Disabled(busy)
		ui.TextInput(address).Placeholder("wss://host/v1/runtime").Label(tr("Remote address")).Disabled(busy)
		ui.TextInput(secret).Password(true).Placeholder(tr("Access token")).OnSubmit(connect).Label(tr("Access token")).Disabled(busy)
		ui.Checkbox(remember, tr("Remember token in the system credential store")).Disabled(busy)
		ui.Text(tr("Remote services keep their own sessions and model settings. Local shells are unavailable.")).Style(muted)
		ui.Row().Style(s.Justify(s.End), s.Gap(8)).Children(func() {
			ui.Button(tr("Cancel")).OnClick(w.dismiss)
			ui.PrimaryButton(func() string {
				if busy.Get() {
					return tr("Connecting…")
				}
				return tr("Connect")
			}).Disabled(busy).OnClick(connect)
		})
	})
	if connectNow && (w.credentials[old.Address] != "" || old.Remember) {
		connect()
	}
}

func (w *Window) settingsMenu(m *ui.Menu) {
	m.Item(tr("Appearance…")).OnClick(w.appearance)
	m.Item(tr("Local settings…")).OnClick(func() { w.localSettings("") })
	if w.target.dir != "" {
		m.Item(tr("Workspace settings…")).OnClick(func() { w.localSettings(w.target.dir) })
	}
	if w.peer != nil {
		m.Item(tr("MCP servers…")).OnClick(w.mcpServers)
	}
	if w.peer != nil {
		m.Submenu(tr("Session settings"), w.sessionOptions)
	}
	m.Item(tr("Quick window")).Checked(w.desktop.quick.Peek()).OnClick(w.toggleQuick)
	m.Submenu(tr("Remote services"), w.remoteMenu)
}
