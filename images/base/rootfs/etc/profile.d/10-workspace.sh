# Interactive bash shells: activate mise (per-project tool versions), set a plain
# prompt (/etc/bash/workspace.bash replaces it with starship) and show the MOTD.
# Non-interactive agent shells get the same tools through PATH/shims set in the image ENV.
if [ -n "${BASH_VERSION:-}" ] && [ -t 0 ]; then
  eval "$(mise activate bash)"
  # The kernel hostname is always "actor" (Substrate); workspace-entrypoint seeds "quark8s" and workspace-gateway pushes <github>@<node> into /etc/machine-info.
  _ws_host() {
    _ws_l=
    { IFS='=' read -r _ _ws_l </etc/machine-info; } 2>/dev/null
    printf '%s' "${_ws_l:-quark8s}"
  }
  PS1='$(_ws_host):\w\$ '
  # Login banner once per terminal: nested shells and tmux panes inherit the variable.
  if [ -z "${WORKSPACE_MOTD_SHOWN:-}" ]; then
    export WORKSPACE_MOTD_SHOWN=1
    /usr/local/bin/workspace-motd
  fi
fi
