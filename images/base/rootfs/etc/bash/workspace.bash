# Interactive bash defaults for every workspace user: history, colors, aliases, completion, a starship prompt and
# ble.sh (syntax highlighting, autosuggestions). Sourced at the end of /etc/bash.bashrc (after 10-workspace.sh), so
# ~/.bashrc runs after it and can override any of it. Nothing is cloned or built at runtime: ble.sh is unpacked into
# /usr/share/blesh at image build time (images/base/Containerfile).
# Interactive TTY shells only: agent shells (`bash -ic` on a pipe) skip it.
case $- in *i*) ;; *) return 0 ;; esac
[ -t 0 ] || return 0
[ "${TERM:-dumb}" = dumb ] && return 0

# SSH sessions can start without the image's locale. Set it before ble.sh initializes.
export LANG="${LANG:-C.UTF-8}"

# ---- ble.sh: source first (starship detects it), attach at the first prompt ----
# WORKSPACE_BLE=0 turns it off (plain readline). WORKSPACE_BLE_DIR overrides the install path (testing).
_ws_ble=${WORKSPACE_BLE_DIR:-/usr/share/blesh}/ble.sh
if [ "${WORKSPACE_BLE:-1}" != 0 ] && [ -r "$_ws_ble" ] && [ "${BASH_VERSINFO[0]}" -ge 5 ]; then
  _ws_blerc=${WORKSPACE_BLERC:-/etc/blerc}
  [ -r "$_ws_blerc" ] || _ws_blerc=
  # shellcheck disable=SC1090
  source "$_ws_ble" --attach=prompt ${_ws_blerc:+--rcfile "$_ws_blerc"}
  unset _ws_blerc
fi
unset _ws_ble

# ---- History (Ubuntu's bashrc sets nothing here; ble.sh autosuggestions draw from it) ----
HISTFILE=${HISTFILE:-$HOME/.bash_history}
HISTSIZE=50000
HISTFILESIZE=100000
HISTCONTROL=ignoreboth:erasedups   # no duplicates, and commands typed with a leading space stay out
shopt -s histappend cmdhist histverify

# ---- Shell options ----
shopt -s checkwinsize autocd cdspell dirspell globstar nocaseglob no_empty_cmd_completion 2>/dev/null

# ---- Hooks run before each prompt ----
# PROMPT_COMMAND is a string for some tools (mise) and an array for others: append to whichever it is.
_ws_add_precmd() {
  # shellcheck disable=SC2178,SC2128  # the declare -p test picks the right form
  if [[ $(declare -p PROMPT_COMMAND 2>/dev/null) == "declare -a"* ]]; then
    PROMPT_COMMAND+=("$1")
  else
    PROMPT_COMMAND="${PROMPT_COMMAND:+$PROMPT_COMMAND;}$1"
  fi
}

# ---- Colors and Ubuntu's default aliases (from /etc/skel/.bashrc; /home/dev is created without skel) ----
if [ -r ~/.dircolors ]; then eval "$(dircolors -b ~/.dircolors)"; else eval "$(dircolors -b)"; fi
alias ls='ls --color=auto' grep='grep --color=auto' fgrep='fgrep --color=auto' egrep='egrep --color=auto' \
  diff='diff --color=auto' ip='ip -color=auto'
alias ll='ls -lah' la='ls -A' l='ls -CF'
alias ..='cd ..' ...='cd ../..' md='mkdir -p' c=clear h=history
alias df='df -h' free='free -h' gs='git status -s' ds='git diff --staged' ta='tmux attach' tl='tmux list-sessions'

# Colored man pages and `less -R` (ANSI passes through).
export LESS=${LESS:--R}
export LESS_TERMCAP_mb=$'\e[1;31m' LESS_TERMCAP_md=$'\e[1;36m' LESS_TERMCAP_me=$'\e[0m' \
  LESS_TERMCAP_so=$'\e[01;33m' LESS_TERMCAP_se=$'\e[0m' LESS_TERMCAP_us=$'\e[1;32m' LESS_TERMCAP_ue=$'\e[0m'

# ---- Completion ----
# The bash-completion package provides git, kubectl, etc. Without it only the basics in /usr/share/bash-completion work.
if ! shopt -oq posix; then
  if [ -r /usr/share/bash-completion/bash_completion ]; then
    # shellcheck disable=SC1091
    . /usr/share/bash-completion/bash_completion
  elif [ -r /etc/bash_completion ]; then
    # shellcheck disable=SC1091
    . /etc/bash_completion
  fi
fi
bind 'set completion-ignore-case on'
bind 'set completion-map-case on'          # hyphen and underscore match each other
bind 'set show-all-if-ambiguous on'        # first Tab lists the matches
bind 'set colored-stats on'                # LS_COLORS in the match list
bind 'set colored-completion-prefix on'
bind 'set mark-symlinked-directories on'
bind 'set menu-complete-display-prefix on'
# Up/Down search history by what is already typed.
bind '"\e[A": history-search-backward'
bind '"\e[B": history-search-forward'
bind '"\eOA": history-search-backward'
bind '"\eOB": history-search-forward'

# ---- Prompt: starship, config and workspace label from /etc/starship.toml and /etc/machine-info ----
# The kernel hostname is always "actor"; the workspace label comes from /etc/machine-info (see 10-workspace.sh) and
# starship shows it through env_var.WORKSPACE_LABEL. Read without a subshell, before each prompt (the gateway can change it).
_ws_label() {
  local _k label
  { IFS='=' read -r _k label </etc/machine-info; } 2>/dev/null
  export WORKSPACE_LABEL=${label:-quark8s}
}
_ws_label
_ws_add_precmd _ws_label
# A user's ~/.config/starship.toml wins over the image's.
[ -n "${STARSHIP_CONFIG:-}" ] || [ -e "${XDG_CONFIG_HOME:-$HOME/.config}/starship.toml" ] || export STARSHIP_CONFIG=/etc/starship.toml
if command -v starship >/dev/null 2>&1; then
  eval "$(starship init bash)"
else
  _ws_label
  PS1='\[\e[36m\]$WORKSPACE_LABEL\[\e[0m\] \[\e[1;34m\]\w\[\e[0m\]\n\$ '
fi

# ---- Terminal title: (bash) <dir> <host>; ble.sh's preexec hook swaps in the running command ----
_ws_title_precmd() { printf '\e]0;(bash) %s %s\a' "${PWD##*/}" "${WORKSPACE_LABEL:-${HOSTNAME%%.*}}"; }
_ws_add_precmd _ws_title_precmd
if [ -n "${BLE_VERSION:-}" ]; then
  _ws_title_preexec() { printf '\e]0;(%s) %s %s\a' "${1%% *}" "${PWD##*/}" "${WORKSPACE_LABEL:-${HOSTNAME%%.*}}"; }
  blehook PREEXEC+=_ws_title_preexec
fi
