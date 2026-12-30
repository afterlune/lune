#!/bin/bash
# Stdio MCP launcher. Mount only a dedicated test bundle, never the user's home.
# desktop-lab.sh /absolute/cua-driver /absolute/test-bundle ./application [args...]
set -euo pipefail
if (( $# < 3 )); then echo "usage: $0 DRIVER TEST_BUNDLE PROGRAM [args...]" >&2; exit 2; fi
mode=mcp
case "$1" in
  --ui|--check) mode=$1; shift ;;
esac
driver=$(realpath -e "$1")
bundle=$(realpath -e "$2")
shift 2
[[ -x $driver && -d $bundle && $bundle != / && $bundle != "$HOME" ]]
# No host display sockets, bus, credentials or network. Xvfb is only a display.
exec 3>&1 1>&2
exec /usr/bin/bwrap --unshare-all --die-with-parent --new-session --clearenv \
  --ro-bind /usr /usr --tmpfs /usr/local --symlink usr/lib /lib --symlink usr/lib64 /lib64 --symlink usr/bin /bin \
  --ro-bind /etc/X11 /etc/X11 --ro-bind /etc/fonts /etc/fonts --ro-bind /etc/ld.so.cache /etc/ld.so.cache \
  --ro-bind /etc/alternatives /etc/alternatives --ro-bind /etc/passwd /etc/passwd --ro-bind /etc/group /etc/group \
  --ro-bind /etc/dbus-1 /etc/dbus-1 --proc /proc --dev /dev --tmpfs /tmp --dir /tmp/.X11-unix --dir /tmp/home \
  --setenv HOME /tmp/home --setenv PATH /usr/bin:/bin --setenv LANG C.UTF-8 \
  --ro-bind "$driver" /driver --ro-bind "$bundle" /app --chdir /app \
  xvfb-run -s "-screen 0 1280x900x24 -extension GLX" -a dbus-run-session -- bash -ec '
    mode=$1; shift
    if [[ $mode == --ui ]]; then exec /driver scripts/eval-ui.mjs electron >&3; fi
    # Start the private accessibility registry before GTK connects. A mapped
    # X11 window alone does not mean the driver can see its widgets.
    address=$(dbus-send --session --print-reply=literal --dest=org.a11y.Bus /org/a11y/bus org.a11y.Bus.GetAddress)
    export AT_SPI_BUS_ADDRESS="${address//[[:space:]]/}"
    children() {
      dbus-send --bus="$AT_SPI_BUS_ADDRESS" --print-reply --dest=org.a11y.atspi.Registry \
        /org/a11y/atspi/accessible/root org.a11y.atspi.Accessible.GetChildren
    }
    children >/dev/null
    "$@" </dev/null 3>&- &
    pid=$!
    # The driver binds to the live process identity after its window opens.
    for ((i=0; i<100; i++)); do
      kill -0 "$pid"
      if xwininfo -root -tree | grep -qP "0x[0-9a-f]+ \""; then break; fi
      sleep .05
    done
    if [[ $mode == --check ]]; then
      for ((i=0; i<100; i++)); do
        kill -0 "$pid"
        if children | grep -q "object path"; then break; fi
        sleep .05
      done
      if (( i == 100 )); then echo "GTK fixture did not register with AT-SPI" >&2; exit 1; fi
      export LUNE_CUA_FIXTURE_PID=$pid
      exec /app/check -test.run="^TestIsolatedDesktop$" -test.v >&3
    fi
    sleep 0.5
    exec /driver mcp --pid "$pid" >&3
  ' lab "$mode" "$@"
