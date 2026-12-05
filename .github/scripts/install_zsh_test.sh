#!/usr/bin/env bash
# Tab в zsh после install.sh (#718, T5–T6; план «Процесса» 1.7 §5) — на
# настоящем zsh, временном HOME и локальном выпуске (CLOUDRU_VM_BASE_URL
# file://, свой checksums.txt), без сети:
#   T5  в zsh без каталога $HOME в $fpath _evo ложится в
#       ${XDG_DATA_HOME:-$HOME/.local/share}/zsh/site-functions, а ~/.zshrc
#       получает один блок, который добавляет этот каталог в $fpath;
#       повторная установка блок не удваивает; --uninstall убирает и _evo,
#       и блок;
#   T6  привязка переживает второй compinit: после установки
#       zsh -i -c 'compinit; compinit; print -r -- ${_comps[evo]}' не пусто.
# Шаг CI — на macOS (zsh там есть всегда). Пока PENDING=1, правки
# install.sh нет, и проверка ждёт, что хотя бы одно условие не выполнено:
# строка снимается правкой «разработки» (Closes by 1.7).
#   T5  EVO_ZSHRC=0 (вид EVO_ACTIVE_HELP=0, #718): _evo ложится в
#       site-functions, ~/.zshrc не тронут, install.sh печатает строку с
#       $fpath, которую человек добавит сам; --uninstall убирает _evo.
set -euo pipefail

PENDING=0

zsh=$(command -v zsh) || { echo "install_zsh_test: нет zsh" >&2; exit 1; }
root=$(git rev-parse --show-toplevel)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

case "$(uname -s)" in Linux) os=linux ;; Darwin) os=darwin ;; *) echo "ОС $(uname -s)" >&2; exit 1 ;; esac
case "$(uname -m)" in x86_64 | amd64) arch=amd64 ;; aarch64 | arm64) arch=arm64 ;; *) echo "arch $(uname -m)" >&2; exit 1 ;; esac

mkdir -p "$work/pkg" "$work/rel/v9.9.9" "$work/home" "$work/home-off" "$work/bin"
(cd "$root" && go build -o "$work/pkg/evo" ./cmd/evo)
cp "$work/pkg/evo" "$work/pkg/cloudru-vm"
archive="evo_9.9.9_${os}_${arch}.tar.gz"
tar -czf "$work/rel/v9.9.9/$archive" -C "$work/pkg" evo cloudru-vm
if command -v sha256sum >/dev/null 2>&1; then sum=$(sha256sum "$work/rel/v9.9.9/$archive" | cut -d' ' -f1); else sum=$(shasum -a 256 "$work/rel/v9.9.9/$archive" | cut -d' ' -f1); fi
echo "$sum  $archive" >"$work/rel/v9.9.9/checksums.txt"

# home и zshrc_env — HOME установки и значение EVO_ZSHRC (пусто — правка
# ~/.zshrc по умолчанию).
home="$work/home"
zshrc_env=
run_install() {
	env -i PATH="$work/bin:/usr/bin:/bin:/usr/sbin:/sbin" HOME="$home" SHELL="$zsh" INSTALL_DIR="$work/bin" EVO_ZSHRC="$zshrc_env" \
		CLOUDRU_VM_VERSION=v9.9.9 CLOUDRU_VM_BASE_URL="file://$work/rel" sh "$root/install.sh" "$@" >"$work/install.log" 2>&1 ||
		{ cat "$work/install.log" >&2; return 1; }
}

failed=()
check() { # описание, команда…
	local what=$1
	shift
	if ! "$@"; then failed+=("$what"); fi
}

site="$work/home/.local/share/zsh/site-functions"
rc="$work/home/.zshrc"
blocks() {
	if [ -f "$rc" ]; then grep -c 'fpath.*zsh/site-functions' "$rc" || true; else echo 0; fi
}

run_install
check "T5: _evo в $site" test -f "$site/_evo"
check "T5: ~/.zshrc добавляет $site в \$fpath одним блоком" test "$(blocks)" -eq 1
# compinit без -u, как в ~/.zshrc у людей: каталог, который install.sh
# создаёт, проходит проверку безопасности compaudit.
# shellcheck disable=SC2016 # ${_comps[evo]} раскрывает zsh, не bash
comps=$(env -i PATH="$work/bin:/usr/bin:/bin" HOME="$work/home" SHELL="$zsh" "$zsh" -i -c 'autoload -Uz compinit; compinit; compinit; print -r -- ${_comps[evo]}' 2>/dev/null </dev/null || true)
check "T6: после второго compinit _comps[evo] не пусто" test -n "$comps"
run_install
check "T5: повторная установка — блок в ~/.zshrc один" test "$(blocks)" -eq 1
# Редактор добавил пробел в конце метки и сохранил файл с CRLF: повторная
# установка находит блок и заменяет его, а не дописывает второй (Qwen, #775).
cr=$(printf '\r')
sed "s/^\(# >>> evo.*\)\$/\1 /; s/^\(# <<< evo <<<\)\$/\1$cr/" "$rc" >"$rc.edited" && cat "$rc.edited" >"$rc" && rm -f "$rc.edited"
run_install
check "T5: метки с пробелом и \\r в конце — блок в ~/.zshrc один" test "$(blocks)" -eq 1
run_install --uninstall
check "T5: --uninstall убирает _evo" test ! -e "$site/_evo"
check "T5: --uninstall убирает блок из ~/.zshrc" test "$(blocks)" -eq 0

# EVO_ZSHRC=0: ~/.zshrc человека остаётся байт в байт.
home="$work/home-off"
zshrc_env=0
site="$home/.local/share/zsh/site-functions"
rc="$home/.zshrc"
printf '# свой ~/.zshrc\nautoload -Uz compinit && compinit\n' >"$rc"
cp "$rc" "$work/zshrc.before"
run_install
check "T5: EVO_ZSHRC=0 — _evo в $site" test -f "$site/_evo"
check "T5: EVO_ZSHRC=0 — ~/.zshrc не тронут" cmp -s "$rc" "$work/zshrc.before"
check "T5: EVO_ZSHRC=0 — install.sh печатает строку, которая добавляет site-functions в \$fpath" grep -q 'fpath.*zsh/site-functions' "$work/install.log"
run_install --uninstall
check "T5: EVO_ZSHRC=0, --uninstall убирает _evo" test ! -e "$site/_evo"
check "T5: EVO_ZSHRC=0, --uninstall не трогает ~/.zshrc без блока" cmp -s "$rc" "$work/zshrc.before"

# Блок без пустой строки перед ним и блок в начале файла: --uninstall
# убирает строки между метками, файл — байт в байт прежний (#775).
# sh_install home [env…] [-- args…] — install.sh в home с zsh по умолчанию.
sh_install() {
	local h=$1
	shift
	local envs=()
	while [ $# -gt 0 ] && [ "$1" != -- ]; do envs+=("$1"); shift; done
	[ "${1:-}" = -- ] && shift
	env -i PATH="${pre_path:-}$work/bin:/usr/bin:/bin:/usr/sbin:/sbin" HOME="$h" SHELL="$zsh" INSTALL_DIR="$work/bin" \
		CLOUDRU_VM_VERSION=v9.9.9 CLOUDRU_VM_BASE_URL="file://$work/rel" ${envs[@]+"${envs[@]}"} sh "$root/install.sh" "$@" >"$work/install.log" 2>&1
}
for start in "a" ""; do
	h="$work/home-edge"
	rm -rf "$h" && mkdir -p "$h"
	if [ -n "$start" ]; then printf '%s\n' "$start" >"$h/.zshrc"; else : >"$h/.zshrc"; fi
	cp "$h/.zshrc" "$work/edge.before"
	sh_install "$h"
	# Пустую строку перед блоком человек убрал.
	awk 'NR > 1 && prev == "" && /^# >>> evo/ { lines[n - 1] = $0; prev = $0; next } { lines[n++] = $0; prev = $0 } END { for (i = 0; i < n; i++) print lines[i] }' "$h/.zshrc" >"$h/.zshrc.x" && cat "$h/.zshrc.x" >"$h/.zshrc" && rm -f "$h/.zshrc.x"
	sh_install "$h" -- --uninstall
	check "T5: блок без пустой строки перед ним (файл «${start:-пустой}») — --uninstall возвращает файл байт в байт" cmp -s "$h/.zshrc" "$work/edge.before"
done

# Конечную метку человек стёр: блок повреждён — ни --uninstall, ни повторная
# установка файл не трогают и называют, что убрать вручную.
h="$work/home-broken"
mkdir -p "$h" && printf 'top\n' >"$h/.zshrc"
sh_install "$h"
grep -v '^# <<< evo <<<' "$h/.zshrc" >"$h/.zshrc.x" && printf 'after\n' >>"$h/.zshrc.x" && cat "$h/.zshrc.x" >"$h/.zshrc" && rm -f "$h/.zshrc.x"
cp "$h/.zshrc" "$work/broken.before"
if sh_install "$h" -- --uninstall; then failed+=("T5: повреждённый блок — --uninstall отказывает"); fi
check "T5: повреждённый блок — --uninstall называет его" grep -q 'повреждён' "$work/install.log"
check "T5: повреждённый блок — --uninstall не трогает ~/.zshrc" cmp -s "$h/.zshrc" "$work/broken.before"
if sh_install "$h"; then failed+=("T5: повреждённый блок — установка отказывает"); fi
check "T5: повреждённый блок — установка не трогает ~/.zshrc" cmp -s "$h/.zshrc" "$work/broken.before"

# Запись ~/.zshrc оборвалась (подменённый cat падает после того, как
# оболочка обрезала файл): копия остаётся, путь к ней назван, код — ошибка.
h="$work/home-failwrite"
mkdir -p "$h" "$work/failbin" && printf 'mine\n' >"$h/.zshrc"
cp "$h/.zshrc" "$work/failwrite.before"
sh_install "$h"
cat >"$work/failbin/cat" <<'FAKE'
#!/bin/sh
case "${1:-}" in *.evo.*) exit 1 ;; esac
exec /bin/cat "$@"
FAKE
chmod +x "$work/failbin/cat"
if pre_path="$work/failbin:" sh_install "$h" -- --uninstall; then failed+=("T5: сбой записи — --uninstall отказывает"); fi
pre_path=
check "T5: сбой записи — путь копии в выводе" grep -q "$h/.zshrc.evo-backup" "$work/install.log"
check "T5: сбой записи — копия хранит файл с блоком" grep -q '^mine$' "$h/.zshrc.evo-backup"

# ZDOTDIR: блок — в $ZDOTDIR/.zshrc, ~/.zshrc не создаётся.
h="$work/home-zdot"
mkdir -p "$h/zd" && printf 'zd\n' >"$h/zd/.zshrc"
sh_install "$h" ZDOTDIR="$h/zd"
check "T5: ZDOTDIR — блок в \$ZDOTDIR/.zshrc" grep -q '^# >>> evo' "$h/zd/.zshrc"
check "T5: ZDOTDIR — ~/.zshrc не создан" test ! -e "$h/.zshrc"
# T6 с ZDOTDIR: zsh читает $ZDOTDIR/.zshrc, блок оттуда даёт привязку
# после второго compinit, как без ZDOTDIR.
# shellcheck disable=SC2016 # ${_comps[evo]} раскрывает zsh, не bash
zcomps=$(env -i PATH="$work/bin:/usr/bin:/bin" HOME="$h" ZDOTDIR="$h/zd" SHELL="$zsh" "$zsh" -i -c 'autoload -Uz compinit; compinit; compinit; print -r -- ${_comps[evo]}' 2>/dev/null </dev/null || true)
check "T6: ZDOTDIR — после второго compinit _comps[evo] не пусто" test -n "$zcomps"
sh_install "$h" ZDOTDIR="$h/zd" -- --uninstall
check "T5: ZDOTDIR — --uninstall убирает блок" test "$(cat "$h/zd/.zshrc")" = zd

# #2039: ни установка с игнорируемым SIGPIPE, ни completion_files в пайпе с
# ранним закрытием читателя не печатают Broken pipe / write error в stderr.
sed '$d' "$root/install.sh" >"$work/install_funcs.sh"
mkdir -p "$work/bcomp/bash-completion" "$work/pipe-bin"
: >"$work/bcomp/bash-completion/bash_completion"
for u in sh uname tar gzip curl sha256sum shasum cut id awk cp cat cmp rm rmdir mkdir dirname chmod mv mktemp sed grep head bash; do
	if p=$(command -v "$u" 2>/dev/null); then ln -sf "$p" "$work/pipe-bin/$u"; fi
done
ln -sf "$zsh" "$work/pipe-bin/zsh"
printf '#!/bin/sh\nexit 0\n' >"$work/pipe-bin/fish" && chmod +x "$work/pipe-bin/fish"
# shellcheck disable=SC2016 # $1 раскрывает дочерний sh
env -i PATH="$work/pipe-bin" HOME="$work/home" XDG_DATA_DIRS="$work/bcomp" \
	sh -c 'trap "" PIPE; . "$1"; completion_files | grep -q "^bash "; completion_files | head -n 1 >/dev/null' _ "$work/install_funcs.sh" 2>"$work/pipe.err"
check "#2039: completion_files в пайпе с ранним закрытием — stderr пуст" test ! -s "$work/pipe.err"

h="$work/home-pipe"
mkdir -p "$h"
# shellcheck disable=SC2016 # $1 раскрывает дочерний sh
env -i PATH="$work/pipe-bin" HOME="$h" SHELL="$zsh" XDG_DATA_DIRS="$work/bcomp" INSTALL_DIR="$work/bin" \
	CLOUDRU_VM_VERSION=v9.9.9 CLOUDRU_VM_BASE_URL="file://$work/rel" \
	sh -c 'trap "" PIPE; exec sh "$1"' _ "$root/install.sh" >"$work/pipe-install.out" 2>"$work/pipe-install.err"
if grep -qE 'Broken pipe|write error' "$work/pipe-install.err"; then
	failed+=("#2039: install.sh напечатал Broken pipe в stderr")
fi

# #2046: чистый HOME из zsh с пустым ~/.config/fish без fish в PATH, каталогом
# чужого приложения ~/.docker/completions в $fpath и bash без bash-completion
# (затем с bash-completion).
mkdir -p "$work/nofish-bin" "$work/no-bcomp"
for u in sh uname tar gzip curl sha256sum shasum cut id awk cp cat cmp rm rmdir mkdir dirname chmod mv mktemp sed grep bash; do
	if p=$(command -v "$u" 2>/dev/null); then ln -sf "$p" "$work/nofish-bin/$u"; fi
done
ln -sf "$zsh" "$work/nofish-bin/zsh"

h="$work/home-2046-nobc"
mkdir -p "$h/.config/fish" "$h/.docker/completions"
# shellcheck disable=SC2016 # $HOME и $fpath раскрывает zsh при чтении ~/.zshenv
printf 'fpath=("$HOME/.docker/completions" $fpath)\n' >"$h/.zshenv"
env -i PATH="$work/nofish-bin" HOME="$h" SHELL="$zsh" XDG_DATA_DIRS="$work/no-bcomp" INSTALL_DIR="$work/bin" \
	CLOUDRU_VM_VERSION=v9.9.9 CLOUDRU_VM_BASE_URL="file://$work/rel" \
	sh "$root/install.sh" >"$work/install.log" 2>&1
check "#2046: без fish в PATH evo.fish не создан даже при ~/.config/fish" test ! -e "$h/.config/fish/completions/evo.fish"
check "#2046: без bash-completion файл дополнения bash не создан" test ! -e "$h/.local/share/bash-completion/completions/evo"
check "#2046: чужой каталог ~/.docker/completions из \$fpath пропущен" test ! -e "$h/.docker/completions/_evo"
check "#2046: дополнение zsh установлено в site-functions" test -f "$h/.local/share/zsh/site-functions/_evo"

h="$work/home-2046-bc"
mkdir -p "$h/.config/fish"
env -i PATH="$work/nofish-bin" HOME="$h" SHELL="$zsh" XDG_DATA_DIRS="$work/bcomp" INSTALL_DIR="$work/bin" \
	CLOUDRU_VM_VERSION=v9.9.9 CLOUDRU_VM_BASE_URL="file://$work/rel" \
	sh "$root/install.sh" >"$work/install.log" 2>&1
check "#2046: с bash-completion файл дополнения bash создан" test -f "$h/.local/share/bash-completion/completions/evo"
check "#2046: с bash-completion и без fish в PATH evo.fish не создан" test ! -e "$h/.config/fish/completions/evo.fish"

# #2047: символьная ссылка ~/.zshrc — ни ссылка, ни целевой файл не меняются,
# в выводе есть строки для ручного подключения.
h="$work/home-symlink"
mkdir -p "$h" "$work/dotfiles"
printf '# dotfiles zshrc\nautoload -Uz compinit && compinit\n' >"$work/dotfiles/zshrc"
cp "$work/dotfiles/zshrc" "$work/dotfiles.before"
ln -s "$work/dotfiles/zshrc" "$h/.zshrc"
link_before=$(readlink "$h/.zshrc")
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp"
check "#2047: ~/.zshrc остаётся символьной ссылкой" test -L "$h/.zshrc"
check "#2047: цель ссылки ~/.zshrc не изменилась" test "$(readlink "$h/.zshrc")" = "$link_before"
check "#2047: содержимое целевого файла байт в байт прежнее" cmp -s "$work/dotfiles/zshrc" "$work/dotfiles.before"
check "#2047: в выводе напечатана строка fpath для ручного подключения" grep -q 'fpath.*zsh/site-functions' "$work/install.log"
check "#2047: _evo установлен в site-functions" test -f "$h/.local/share/zsh/site-functions/_evo"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
check "#2047: после --uninstall ссылка ~/.zshrc сохранена" test -L "$h/.zshrc"
check "#2047: после --uninstall целевой файл байт в байт прежний" cmp -s "$work/dotfiles/zshrc" "$work/dotfiles.before"
check "#2047: --uninstall убрал _evo" test ! -e "$h/.local/share/zsh/site-functions/_evo"

# Каталог стороннего плагина ~/.zsh/plugins/... в $fpath пропускается, а при
# символьной ссылке ~/.zshrc и существующем ~/.zfunc печатаются рабочие строки
# ручного подключения, находящие фактический _evo в новом zsh.
h="$work/home-zfunc-link"
mkdir -p "$h/.zsh/plugins/zsh-completions/src" "$h/.zfunc"
# shellcheck disable=SC2016 # $HOME и $fpath раскрывает zsh при чтении ~/.zshenv
printf 'fpath=("$HOME/.zsh/plugins/zsh-completions/src" "$HOME/.zfunc" $fpath)\n' >"$h/.zshenv"
ln -s "$work/dotfiles/zshrc" "$h/.zshrc"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp"
check "плагин ~/.zsh/plugins/... пропущен" test ! -e "$h/.zsh/plugins/zsh-completions/src/_evo"
check "файл .zfunc/_evo создан" test -f "$h/.zfunc/_evo"
check "символьная ссылка ~/.zshrc при ~/.zfunc не изменена" cmp -s "$work/dotfiles/zshrc" "$work/dotfiles.before"
manual_zfunc=$(sed -n -e 's/^  \(fpath=.*\)/\1/p' -e 's/^  \(if ((.*\)/\1/p' "$work/install.log")
check "при ~/.zfunc и ссылке ~/.zshrc напечатана инструкция" test -n "$manual_zfunc"
rm -f "$h/.zshenv"
# shellcheck disable=SC2016 # ${_comps[evo]} и ${^fpath} раскрывает zsh
got_zfunc=$(env -i PATH="$work/bin:/usr/bin:/bin" HOME="$h" SHELL="$zsh" "$zsh" -c "$manual_zfunc
print -r -- \${_comps[evo]} \${^fpath}/_evo(N[1])" 2>/dev/null </dev/null || true)
check "инструкция для ~/.zfunc находит _evo в новом zsh" test "$got_zfunc" = "_evo $h/.zfunc/_evo"

# Символическая ссылка .zfunc -> .zsh/plugins/zsh-completions/src в начале
# $fpath также пропускается: каталог плагина не тронут, _evo ложится в
# site-functions.
h="$work/home-zfunc-plugin-sym"
mkdir -p "$h/.zsh/plugins/zsh-completions/src"
ln -s "$h/.zsh/plugins/zsh-completions/src" "$h/.zfunc"
# shellcheck disable=SC2016 # $HOME и $fpath раскрывает zsh при чтении ~/.zshenv
printf 'fpath=("$HOME/.zfunc" $fpath)\n' >"$h/.zshenv"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp"
check "ссылка .zfunc -> каталог плагина пропущена" test ! -e "$h/.zsh/plugins/zsh-completions/src/_evo"
check "при ссылке .zfunc -> плагин _evo создан в site-functions" test -f "$h/.local/share/zsh/site-functions/_evo"

# Резервный каталог .local/share/zsh/site-functions, являющийся символической
# ссылкой на каталог плагина, не перезаписывается при установке и не теряет
# плагинный _evo при --uninstall.
h="$work/home-site-plugin-sym"
mkdir -p "$h/.zsh/plugins/zsh-completions/src" "$h/.local/share/zsh"
"$work/pkg/evo" completion zsh >"$h/.zsh/plugins/zsh-completions/src/_evo"
cp "$h/.zsh/plugins/zsh-completions/src/_evo" "$work/plugin-evo.before"
printf '# untouched\n' >"$h/.zshrc"
cp "$h/.zshrc" "$work/site-sym.before"
ln -s "$h/.zsh/plugins/zsh-completions/src" "$h/.local/share/zsh/site-functions"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp"
check "резервная ссылка site-functions -> плагин не изменена при установке" cmp -s "$h/.zsh/plugins/zsh-completions/src/_evo" "$work/plugin-evo.before"
check "при резервной ссылке site-functions -> плагин ~/.zshrc не тронут" cmp -s "$h/.zshrc" "$work/site-sym.before"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
check "резервная ссылка site-functions -> плагин сохраняет _evo после --uninstall" cmp -s "$h/.zsh/plugins/zsh-completions/src/_evo" "$work/plugin-evo.before"

# Устаревшее дополнение v1.6.0 (7640 байт, до блока zstyle в 1.7) в
# ~/.docker/completions/_evo: неизменённый файл убирается при --uninstall, а
# доработанный пользователем (строка вставлена внутрь или в конец) сохраняется
# байт в байт. Симлинк XDG_STATE_HOME с хвостами «//» и «/.» не позволяет
# удалить чужой completions.sha256.
"$work/pkg/evo" completion zsh | awk '
	/^# evo: choose a candidate with the arrows/ { skip = 4; next }
	skip > 0 { skip--; next }
	{ print }
' >"$work/v160_evo"
check "фикстура v1.6.0 _evo имеет размер 7640 байт" test "$(wc -c <"$work/v160_evo" | tr -d ' ')" = 7640

h="$work/home-v160-clean"
mkdir -p "$h/.docker/completions"
cp "$work/v160_evo" "$h/.docker/completions/_evo"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
check "неизменённый v1.6.0 _evo в .docker/completions удалён при --uninstall" test ! -e "$h/.docker/completions/_evo"

h="$work/home-v160-custom"
mkdir -p "$h/.docker/completions"
awk '
	/^# don'\''t run the completion function/ { print "# user custom docker-evo line" }
	{ print }
' "$work/v160_evo" >"$h/.docker/completions/_evo"
cp "$h/.docker/completions/_evo" "$work/v160-custom.before"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp"
sh_install "$h" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
check "доработанный пользователем v1.6.0 _evo сохранён байт в байт после --uninstall" cmp -s "$h/.docker/completions/_evo" "$work/v160-custom.before"

mkdir -p "$work/real-xdg-state/evo"
printf '0123456789abcdef /foreign/file\n' >"$work/real-xdg-state/evo/completions.sha256"
cp "$work/real-xdg-state/evo/completions.sha256" "$work/foreign-sha.before"
ln -s "$work/real-xdg-state" "$work/state-link"
for sfx in "//" "/."; do
	h="$work/home-state-sfx"
	rm -rf "$h" && mkdir -p "$h"
	sh_install "$h" XDG_STATE_HOME="${work}/state-link${sfx}" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
	check "XDG_STATE_HOME со слешами «${sfx}» на симлинке сохраняет чужой completions.sha256" cmp -s "$work/real-xdg-state/evo/completions.sha256" "$work/foreign-sha.before"
done

# Изоляция соседних каталогов XDG_STATE_HOME «state» и «state<LF>» в обе стороны,
# а также уборка/сохранение v1.6.0 _evo при буквальном «\» в $HOME.
st_plain="$work/iso-state"
st_lf_x=$(printf '%s\nx' "$st_plain")
st_lf=${st_lf_x%x}
mkdir -p "$st_plain/evo" "$st_lf"
printf 'aaaa1111 /plain/completion\n' >"$st_plain/evo/completions.sha256"
cp "$st_plain/evo/completions.sha256" "$work/iso-plain.before"
h="$work/home-iso-lf"
mkdir -p "$h"
sh_install "$h" XDG_STATE_HOME="$st_lf" XDG_DATA_DIRS="$work/no-bcomp"
check "XDG_STATE_HOME с завершающим LF создаёт свой манифест" test -f "$st_lf/evo/completions.sha256"
check "установка с XDG_STATE_HOME=state<LF> не трогает соседний state" cmp -s "$st_plain/evo/completions.sha256" "$work/iso-plain.before"
sh_install "$h" XDG_STATE_HOME="$st_lf" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
check "--uninstall с XDG_STATE_HOME=state<LF> убирает свой манифест" test ! -e "$st_lf/evo"
check "--uninstall с XDG_STATE_HOME=state<LF> сохраняет соседний state" cmp -s "$st_plain/evo/completions.sha256" "$work/iso-plain.before"

rm -rf "$st_plain/evo"
mkdir -p "$st_plain" "$st_lf/evo"
printf 'bbbb2222 /lf/completion\n' >"$st_lf/evo/completions.sha256"
cp "$st_lf/evo/completions.sha256" "$work/iso-lf.before"
h="$work/home-iso-plain"
mkdir -p "$h"
sh_install "$h" XDG_STATE_HOME="$st_plain" XDG_DATA_DIRS="$work/no-bcomp"
check "установка с XDG_STATE_HOME=state не трогает соседний state<LF>" cmp -s "$st_lf/evo/completions.sha256" "$work/iso-lf.before"
sh_install "$h" XDG_STATE_HOME="$st_plain" XDG_DATA_DIRS="$work/no-bcomp" -- --uninstall
check "--uninstall с XDG_STATE_HOME=state сохраняет соседний state<LF>" cmp -s "$st_lf/evo/completions.sha256" "$work/iso-lf.before"

h="$work/home\\bs\\clean"
mkdir -p "$h/.docker/completions"
cp "$work/v160_evo" "$h/.docker/completions/_evo"
env -i PATH="$work/nofish-bin" HOME="$h" SHELL=/bin/sh XDG_DATA_DIRS="$work/no-bcomp" INSTALL_DIR="$work/empty-bin" \
	sh "$root/install.sh" --uninstall >"$work/install.log" 2>&1
check "автономный --uninstall с «\\» в HOME удаляет неизменённый v1.6.0 _evo" test ! -e "$h/.docker/completions/_evo"

h="$work/home\\bs\\custom"
mkdir -p "$h/.docker/completions"
cp "$work/v160-custom.before" "$h/.docker/completions/_evo"
env -i PATH="$work/nofish-bin" HOME="$h" SHELL=/bin/sh XDG_DATA_DIRS="$work/no-bcomp" INSTALL_DIR="$work/empty-bin" \
	sh "$root/install.sh" --uninstall >"$work/install.log" 2>&1
check "автономный --uninstall с «\\» в HOME сохраняет доработанный v1.6.0 _evo" cmp -s "$h/.docker/completions/_evo" "$work/v160-custom.before"

# XDG_DATA_HOME с буквальным символом $ в имени каталога: напечатанная строка
# не раскрывает $DOLLAR повторно, и новый zsh находит фактический файл _evo.
h="$work/home-dollar"
# shellcheck disable=SC2016 # буквальный $DOLLAR в имени каталога намеренный
xdg_dollar="$h/data\$DOLLAR's/share"
mkdir -p "$h"
ln -s "$work/dotfiles/zshrc" "$h/.zshrc"
sh_install "$h" XDG_DATA_HOME="$xdg_dollar" XDG_DATA_DIRS="$work/no-bcomp" DOLLAR=WRONG
manual_dollar=$(sed -n -e 's/^  \(fpath=.*\)/\1/p' -e 's/^  \(if ((.*\)/\1/p' "$work/install.log")
# shellcheck disable=SC2016 # ${_comps[evo]} и ${^fpath} раскрывает zsh
got_dollar=$(env -i PATH="$work/bin:/usr/bin:/bin" HOME="$h" DOLLAR=WRONG SHELL="$zsh" "$zsh" -c "$manual_dollar
print -r -- \${_comps[evo]} \${^fpath}/_evo(N[1])" 2>/dev/null </dev/null || true)
check "XDG_DATA_HOME с буквальным \$: новый zsh находит _evo" test "$got_dollar" = "_evo $xdg_dollar/zsh/site-functions/_evo"

if [ "$PENDING" = 1 ]; then
	if [ ${#failed[@]} -eq 0 ]; then
		echo "install_zsh_test: все условия T5–T6 выполнены — снимите PENDING (Closes by 1.7)" >&2
		exit 1
	fi
	echo "install_zsh_test: PENDING (Closes by 1.7), не выполнено: ${failed[*]}"
	exit 0
fi
if [ ${#failed[@]} -gt 0 ]; then
	printf 'install_zsh_test: не выполнено: %s\n' "${failed[@]}" >&2
	exit 1
fi
echo "install_zsh_test: OK"
