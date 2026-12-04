#!/bin/sh
# Установка evo из GitHub Releases (Linux, macOS). До v2.0 рядом ставится
# alias cloudru-vm (тот же бинарь под старым именем): скрипты и настройки
# MCP со старым именем продолжают работать и получают ту же версию.
#
#   curl -fsSL https://raw.githubusercontent.com/shatim-ops/evo-cli/main/install.sh | sh
#
# Переменные окружения:
#   CLOUDRU_VM_VERSION  тег релиза, например v1.0.0 (по умолчанию —
#                       последний стабильный; pre-release надо назвать явно)
#   INSTALL_DIR         куда положить бинари (по умолчанию /usr/local/bin
#                       для root, иначе ~/.local/bin)
#   CLOUDRU_VM_BASE_URL откуда качать вместо GitHub (зеркало, проверка
#                       скрипта); ожидается <base>/<тег>/<файл>
#
#   EVO_ZSHRC           0 — не трогать ~/.zshrc (см. ниже)
#
# Автодополнение по Tab ставится для установленных в PATH оболочек туда, где
# оболочка находит его сама, без правки её конфигов: fish, bash (если установлен
# пакет bash-completion), zsh — если в $fpath есть свой каталог zsh в домашнем
# каталоге. Иначе для zsh _evo ложится в
# ${XDG_DATA_HOME:-~/.local/share}/zsh/site-functions, и в конец ~/.zshrc
# дописывается блок между метками «# >>> evo» и «# <<< evo <<<»: каталог в
# $fpath и подключение _evo. Повторная установка заменяет блок, а не
# удваивает; EVO_ZSHRC=0 или символьная ссылка ~/.zshrc — файл не трогать, а
# напечатать строки.
# PowerShell — строка для профиля. Удалить evo, эти файлы и блок:
#
#   curl -fsSL https://raw.githubusercontent.com/shatim-ops/evo-cli/main/install.sh | sh -s -- --uninstall
#
# Скрипт сверяет sha256 архива с checksums.txt релиза. Если в PATH есть
# cosign, он же проверяет подпись checksums.txt (keyless, identity —
# release.yml этого репозитория). Windows: см. README, раздел «Установка».
set -eu

REPO="shatim-ops/evo-cli"
# Имя репозитория до 15.10.2026: им подписаны v1.0.0-rc.1 и rc.2.
LEGACY_REPO="shatim-ops/cloudru-vm-cli"
BINARY="evo"
# Убрать в v2.0 вместе с alias в .goreleaser.yaml.
LEGACY_ALIAS="cloudru-vm"

say() { printf '%s\n' "$*" >&2; }
die() { say "install.sh: $*"; exit 1; }

need() {
	command -v "$1" >/dev/null 2>&1 || die "нужна утилита $1"
}

# Без cosign целостность держится на TLS: checksums.txt приходит оттуда же,
# откуда архив. Поэтому для https-адреса curl не идёт ни на что, кроме
# https, и в том числе по редиректам (GitHub отдаёт файлы релиза редиректом
# на другой хост): иначе «https → http» отдал бы архив и суммы тому, кто
# сидит в сети.
download() { # url file
	if command -v curl >/dev/null 2>&1; then
		case "$1" in
		https://*) curl --proto '=https' --tlsv1.2 -fsSL -o "$2" "$1" ;;
		*) curl -fsSL -o "$2" "$1" ;;
		esac
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		die "нужен curl или wget"
	fi
}

detect_os() {
	case "$(uname -s)" in
	Linux) echo linux ;;
	Darwin) echo darwin ;;
	*) die "ОС $(uname -s) не поддерживается скриптом; для Windows — zip из релиза" ;;
	esac
}

detect_arch() {
	case "$(uname -m)" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	*) die "архитектура $(uname -m) не поддерживается (есть amd64, arm64)" ;;
	esac
}

# Последний стабильный тег — из редиректа /releases/latest, без API и его
# лимитов. Pre-release (rc) туда не попадает.
latest_tag() {
	need curl
	url=$(curl --proto '=https' --tlsv1.2 -fsSL -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest") ||
		die "не удалось узнать последний релиз; задайте CLOUDRU_VM_VERSION"
	tag=${url##*/}
	case "$tag" in
	v*) echo "$tag" ;;
	*) die "стабильного релиза пока нет; задайте CLOUDRU_VM_VERSION, например v1.0.0" ;;
	esac
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	else
		die "нужен sha256sum или shasum"
	fi
}

install_dir() {
	dir=${INSTALL_DIR:-}
	if [ -z "$dir" ]; then
		if [ "$(id -u)" -eq 0 ]; then dir=/usr/local/bin; else dir="$HOME/.local/bin"; fi
	fi
	echo "$dir"
}

# has_bash_completion: установлен ли пакет bash-completion (без него bash
# каталог ~/.local/share/bash-completion/completions не читает).
has_bash_completion() {
	bc_sys=1
	if [ -n "${XDG_DATA_DIRS:-}" ]; then
		bc_rest="$XDG_DATA_DIRS:"
		case ":${XDG_DATA_DIRS}:" in
		*:/usr/share:* | *:/usr/share/:* | *:/usr/local/share:* | *:/usr/local/share/:*) ;;
		*) bc_sys=0 ;;
		esac
	else
		bc_rest="/usr/local/share:/usr/share:"
	fi
	if [ "$bc_sys" = 1 ]; then
		for bc_f in /etc/bash_completion /opt/homebrew/etc/profile.d/bash_completion.sh /usr/local/etc/profile.d/bash_completion.sh; do
			[ -r "$bc_f" ] && return 0
		done
		bc_rest="${bc_rest}/opt/homebrew/share:/opt/local/share:$HOME/.nix-profile/share:"
	fi
	while [ -n "$bc_rest" ]; do
		bc_dir=${bc_rest%%:*}
		bc_rest=${bc_rest#*:}
		[ -n "$bc_dir" ] && [ -r "${bc_dir%/}/bash-completion/bash_completion" ] && return 0
	done
	return 1
}

# zsh_own_dir dir: свой каталог автодополнения zsh в домашнем каталоге, а не
# каталог стороннего приложения из $fpath (например ~/.docker/completions).
zsh_own_dir() {
	zd_cand_norm=${1%/}
	zd_conf=${XDG_CONFIG_HOME:-$HOME/.config}
	zd_data=${XDG_DATA_HOME:-$HOME/.local/share}
	case "$zd_cand_norm" in
	"$HOME/.zfunc" | "$HOME/.zfunc/"* | "$HOME/.zfuncs" | "$HOME/.zfuncs/"* | \
		"$HOME/.zsh" | "$HOME/.zsh/"* | \
		"${zd_conf%/}/zsh" | "${zd_conf%/}/zsh/"* | \
		"${zd_data%/}/zsh" | "${zd_data%/}/zsh/"*)
		return 0
		;;
	esac
	if [ -n "${ZDOTDIR:-}" ]; then
		zd_dot=${ZDOTDIR%/}
		case "$zd_dot" in
		"$HOME"/*)
			case "$zd_cand_norm" in
			"$zd_dot/.zfunc" | "$zd_dot/.zfunc/"* | "$zd_dot/.zfuncs" | "$zd_dot/.zfuncs/"* | \
				"$zd_dot/completions" | "$zd_dot/functions" | "$zd_dot/site-functions")
				return 0
				;;
			esac
			;;
		esac
	fi
	return 1
}

# Файлы автодополнения evo, по строке «оболочка путь»: только для реально
# установленных в PATH оболочек туда, где оболочка их находит без правки
# конфигов. Установка пишет их, повторная — перезаписывает, --uninstall
# убирает; чужих файлов скрипт не трогает.
completion_files() {
	data=${XDG_DATA_HOME:-$HOME/.local/share}
	conf=${XDG_CONFIG_HOME:-$HOME/.config}
	cf_nl='
'
	cf_out=""
	if command -v fish >/dev/null 2>&1; then
		cf_out="${cf_out}fish $conf/fish/completions/$BINARY.fish$cf_nl"
	fi
	if command -v bash >/dev/null 2>&1 && has_bash_completion; then
		cf_out="${cf_out}bash $data/bash-completion/completions/$BINARY$cf_nl"
	fi
	if command -v zsh >/dev/null 2>&1; then
		zdir=""
		# shellcheck disable=SC2016 # $fpath раскрывает zsh
		zfpath=$(zsh -c 'for d in $fpath; do print -r -- "$d"; done' 2>/dev/null </dev/null) || zfpath=""
		if [ -n "$zfpath" ]; then
			while IFS= read -r zd_item; do
				if [ -n "$zd_item" ] && zsh_own_dir "$zd_item" && [ -d "$zd_item" ] && [ -w "$zd_item" ]; then
					zdir=$zd_item
					break
				fi
			done <<EOF
$zfpath
EOF
		fi
		# Своего каталога в $fpath нет — общий каталог zsh_site, его в
		# $fpath добавляет блок ~/.zshrc (zshrc_block).
		if [ -z "$zdir" ]; then zdir=$(zsh_site); fi
		cf_out="${cf_out}zsh $zdir/_$BINARY$cf_nl"
	fi
	if [ -n "$cf_out" ]; then
		printf '%s' "$cf_out" 2>/dev/null || true
	fi
}

# zsh_site: каталог _evo, когда в $fpath нет своего каталога zsh в домашнем.
zsh_site() {
	echo "${XDG_DATA_HOME:-$HOME/.local/share}/zsh/site-functions"
}

# Метки блока evo в ~/.zshrc: по ним повторная установка заменяет блок, а
# --uninstall его убирает; строки вне меток скрипт не трогает.
ZSHRC_BEGIN="# >>> evo: автодополнение (install.sh; убрать: install.sh --uninstall; не трогать: EVO_ZSHRC=0) >>>"
ZSHRC_END="# <<< evo <<<"

# zshrc_lines dir: строки, которые добавляют dir в $fpath и подключают
# _evo — после compinit человека (compdef) или своим compinit.
zshrc_lines() {
	# shellcheck disable=SC2016 # $HOME раскрывает zsh при чтении ~/.zshrc
	case $1 in
	"$HOME"/*) d='$HOME'${1#"$HOME"} ;;
	*) d=$1 ;;
	esac
	# shellcheck disable=SC2016 # $fpath раскрывает zsh
	printf 'fpath=("%s" $fpath)\n' "$d"
	# shellcheck disable=SC2016 # $+functions раскрывает zsh
	printf '%s\n' 'if (( $+functions[compdef] )); then autoload -Uz _evo && compdef _evo evo; else autoload -Uz compinit && compinit; fi'
}

print_zshrc_lines() {
	zlines=$(zshrc_lines "$1")
	while IFS= read -r zl; do
		say "  $zl"
	done <<EOF
$zlines
EOF
}

# zshrc_marks: awk, который сравнивает строку rc с метками, не глядя на
# пробелы и \r в её конце (редактор мог их добавить или сохранить файл с
# CRLF): иначе метка не нашлась бы, и повторная установка удвоила бы блок.
ZSHRC_AWK_MARK='function mark(l) { sub(/[ \t\r]+$/, "", l); return l }'

# zshrc_state rc: блок evo в rc — none (его нет), ok (обе метки) или
# broken (начальная метка без конечной: человек стёр её, и всё ниже
# начальной метки выглядело бы блоком).
zshrc_state() {
	[ -f "$1" ] || { echo none; return; }
	awk -v b="$ZSHRC_BEGIN" -v e="$ZSHRC_END" "$ZSHRC_AWK_MARK"'
		mark($0) == b { open = 1; seen = 1; next }
		open && mark($0) == e { open = 0 }
		END { print (!seen ? "none" : open ? "broken" : "ok") }' "$1"
}

# zshrc_unblock rc: убрать блок evo из обычного файла rc, если он есть; права
# файла остаются (запись поверх, а не mv на место). Символьную ссылку скрипт
# не меняет и через неё не пишет. Запись поверх сначала обрезает файл, поэтому
# до неё — копия rc.evo-backup, а удаляется копия только после удачной записи;
# при сбое копия остаётся, путь к ней назван. Копия, которая уже лежит под
# этим именем (от прошлого неудачного запуска или сделана вручную), не
# трогается: своя копия берёт имя, которого ещё нет, и удаляется только она.
# Блок без конечной метки не трогается: ошибка с просьбой убрать его вручную.
zshrc_unblock() {
	rc=$1
	if [ -L "$rc" ]; then
		say "install.sh: $rc — символьная ссылка; файл не тронут"
		return 1
	fi
	case $(zshrc_state "$rc") in
	none) return 0 ;;
	broken)
		say "install.sh: блок evo в $rc повреждён (нет строки «$ZSHRC_END»); файл не тронут — уберите строки блока вручную"
		return 1
		;;
	esac
	ub_tmp="$rc.evo.$$"
	bak="$rc.evo-backup"
	bak_n=0
	while [ -e "$bak" ] || [ -L "$bak" ]; do
		bak_n=$((bak_n + 1))
		bak="$rc.evo-backup.$bak_n"
	done
	# С блоком уходит и пустая строка перед ним, которую дописала установка:
	# после --uninstall файл тот же, что до установки.
	awk -v b="$ZSHRC_BEGIN" -v e="$ZSHRC_END" "$ZSHRC_AWK_MARK"'
		mark($0) == b { skip = 1; held = 0; next }
		skip { if (mark($0) == e) skip = 0; next }
		held { print ""; held = 0 }
		$0 == "" { held = 1; next }
		{ print }
		END { if (held) print "" }' "$rc" >"$ub_tmp" || { rm -f "$ub_tmp"; return 1; }
	if ! cp "$rc" "$bak"; then
		rm -f "$ub_tmp"
		say "install.sh: копия $rc не сделана; файл не тронут"
		return 1
	fi
	if cat "$ub_tmp" >"$rc"; then
		rm -f "$ub_tmp" "$bak"
		return 0
	fi
	rm -f "$ub_tmp"
	say "install.sh: $rc не записан; ваша копия — $bak"
	return 1
}

# zshrc_block [files]: для zsh, у которого _evo лежит в своём каталоге
# (zsh_site), — блок в конце ~/.zshrc, который добавляет каталог в $fpath;
# повторная установка заменяет блок. EVO_ZSHRC=0 или символьная ссылка
# ~/.zshrc — файл не трогать, напечатать строки для ручного подключения.
zshrc_block() {
	command -v zsh >/dev/null 2>&1 || return 0
	site=$(zsh_site)
	zb_files=${1-$(completion_files)}
	zb_nl='
'
	case "$zb_nl$zb_files$zb_nl" in
	*"${zb_nl}zsh $site/"*) ;;
	*) return 0 ;;
	esac
	case "${SHELL:-}" in */zsh) ;; *) return 0 ;; esac
	rc="${ZDOTDIR:-$HOME}/.zshrc"
	if [ "${EVO_ZSHRC:-}" = 0 ]; then
		say "Автодополнение zsh: EVO_ZSHRC=0, ~/.zshrc не тронут; добавьте в него строки:"
		print_zshrc_lines "$site"
		return 0
	fi
	if [ -L "$rc" ]; then
		say "Автодополнение zsh: $rc — символьная ссылка, файл не тронут; добавьте в конфигурацию zsh строки:"
		print_zshrc_lines "$site"
		return 0
	fi
	zshrc_unblock "$rc" || exit 1
	if { printf '\n%s\n' "$ZSHRC_BEGIN" && zshrc_lines "$site" && printf '%s\n' "$ZSHRC_END"; } >>"$rc"; then
		say "Автодополнение zsh: блок evo в $rc (каталог $site в \$fpath). Убрать: install.sh --uninstall; не трогать ~/.zshrc: EVO_ZSHRC=0"
	else
		say "автодополнение zsh: $rc не записан; добавьте в него строки:"
		print_zshrc_lines "$site"
	fi
}

# install_completions bin: файлы автодополнения из установленного бинаря;
# сбой не мешает установке. Список оболочек считается один раз без пайпа к
# раннему читателю.
install_completions() {
	bin=$1
	ic_files=$(completion_files)
	if [ -n "$ic_files" ]; then
		while IFS=' ' read -r sh file; do
			[ -n "$sh" ] || continue
			if ic_err=$( {
				mkdir -p "$(dirname "$file")" &&
					rm -f "$file.new" &&
					"$bin" completion "$sh" >"$file.new" &&
					chmod 0644 "$file.new" &&
					mv -f "$file.new" "$file"
			} 2>&1 ); then
				say "Автодополнение $sh: $file"
			else
				rm -f "$file.new" 2>/dev/null || true
				if [ -n "$ic_err" ]; then
					say "автодополнение $sh не установлено ($file): $ic_err"
				else
					say "автодополнение $sh не установлено: $file"
				fi
			fi
		done <<EOF
$ic_files
EOF
	fi
	# Строки для профиля — с полным путём: каталога установки может не быть
	# в PATH, и профиль не должен падать на «evo: command not found».
	zshrc_block "$ic_files"
	if command -v pwsh >/dev/null 2>&1; then
		say "Автодополнение PowerShell: добавьте в \$PROFILE строку  $bin completion powershell | Out-String | Invoke-Expression"
	fi
	ic_nl='
'
	case "$ic_nl$ic_files$ic_nl" in
	*"${ic_nl}bash "*)
		say "bash: автодополнение подхватит пакет bash-completion в новой оболочке"
		;;
	*)
		case "${SHELL:-}" in
		*/bash)
			if command -v bash >/dev/null 2>&1; then
				say "bash: пакет bash-completion не найден — файл автодополнения не установлен; установите пакет"
			fi
			;;
		esac
		;;
	esac
}

uninstall() {
	dir=$(install_dir)
	for b in "$BINARY" "$LEGACY_ALIAS"; do
		if [ -e "$dir/$b" ] || [ -L "$dir/$b" ]; then
			rm -f "$dir/$b"
			say "Удалено: $dir/$b"
		fi
	done
	un_files=$(completion_files)
	if [ -n "$un_files" ]; then
		while IFS=' ' read -r _ file; do
			if [ -n "$file" ] && { [ -e "$file" ] || [ -L "$file" ]; }; then
				rm -f "$file"
				say "Удалено: $file"
			fi
		done <<EOF
$un_files
EOF
	fi
	data=${XDG_DATA_HOME:-$HOME/.local/share}
	conf=${XDG_CONFIG_HOME:-$HOME/.config}
	for file in \
		"$conf/fish/completions/$BINARY.fish" \
		"$data/bash-completion/completions/$BINARY" \
		"$(zsh_site)/_$BINARY"; do
		if [ -e "$file" ] || [ -L "$file" ]; then
			rm -f "$file"
			say "Удалено: $file"
		fi
	done
	rc="${ZDOTDIR:-$HOME}/.zshrc"
	if [ -L "$rc" ]; then
		if [ "$(zshrc_state "$rc")" != none ]; then
			say "Автодополнение zsh: $rc — символьная ссылка, файл не тронут; уберите блок evo вручную"
		fi
	elif [ "$(zshrc_state "$rc")" != none ]; then
		zshrc_unblock "$rc" || exit 1
		say "Удалено: блок evo из $rc"
	fi
}

main() {
	if [ "${1:-}" = "--uninstall" ]; then
		uninstall
		return
	fi
	need uname
	need tar
	os=$(detect_os)
	arch=$(detect_arch)
	tag=${CLOUDRU_VM_VERSION:-}
	[ -n "$tag" ] || tag=$(latest_tag)
	case "$tag" in v*) ;; *) tag="v$tag" ;; esac
	version=${tag#v}

	base=${CLOUDRU_VM_BASE_URL:-https://github.com/$REPO/releases/download}
	case "$base" in
	https://*) ;;
	*) say "внимание: $base — не https; без cosign подлинность архива не проверяется ничем" ;;
	esac

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT INT TERM

	download "$base/$tag/checksums.txt" "$tmp/checksums.txt" || die "не удалось скачать $base/$tag/checksums.txt"

	if command -v cosign >/dev/null 2>&1; then
		download "$base/$tag/checksums.txt.sigstore.json" "$tmp/checksums.txt.sigstore.json" ||
			die "не удалось скачать подпись checksums.txt.sigstore.json"
		# v1.0.0-rc.1 и rc.2 подписаны до переименования репозитория:
		# identity в сертификате — старое имя.
		signer=$REPO
		case "$tag" in
		v1.0.0-rc.1 | v1.0.0-rc.2) signer=$LEGACY_REPO ;;
		esac
		# Релизы подписывает cosign v3: бандл в формате sigstore v0.3. cosign
		# v2 читает его только с --new-bundle-format (есть с v2.4), без
		# флага — «bundle does not contain cert». Сначала без флага (v3 и
		# старые релизы), затем с ним, если cosign его знает.
		verify() {
			cosign verify-blob "$@" \
				--bundle "$tmp/checksums.txt.sigstore.json" \
				--certificate-identity "https://github.com/$signer/.github/workflows/release.yml@refs/tags/$tag" \
				--certificate-oidc-issuer https://token.actions.githubusercontent.com \
				"$tmp/checksums.txt" >"$tmp/cosign.log" 2>&1
		}
		if ! verify; then
			if cosign verify-blob --help 2>&1 | grep -q -- --new-bundle-format; then
				verify --new-bundle-format
			else
				false
			fi || {
				sed 's/^/  cosign: /' "$tmp/cosign.log" >&2
				die "подпись checksums.txt не прошла проверку cosign (нужен cosign v2.4 или новее)"
			}
		fi
		say "Подпись checksums.txt: OK (cosign)"
	else
		say "cosign не найден: подпись не проверена, только sha256"
	fi

	# Релизы до переименования (v1.0.0-rc.1) выпущены под старым именем:
	# архив cloudru-vm_<версия>_… с одним бинарём cloudru-vm. Какое имя у
	# этого релиза, говорит подписанный checksums.txt.
	bins="$BINARY $LEGACY_ALIAS"
	archive="${BINARY}_${version}_${os}_${arch}.tar.gz"
	want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
	if [ -z "$want" ]; then
		legacy_archive="${LEGACY_ALIAS}_${version}_${os}_${arch}.tar.gz"
		want=$(awk -v f="$legacy_archive" '$2 == f { print $1 }' "$tmp/checksums.txt")
		[ -n "$want" ] || die "$archive нет в checksums.txt"
		archive=$legacy_archive
		bins=$LEGACY_ALIAS
		say "$tag выпущен до переименования в $BINARY: ставлю бинарь $LEGACY_ALIAS"
	fi

	say "Скачиваю $archive ($tag)"
	download "$base/$tag/$archive" "$tmp/$archive" || die "не удалось скачать $base/$tag/$archive"
	got=$(sha256_of "$tmp/$archive")
	[ "$want" = "$got" ] || die "sha256 не совпал: ожидался $want, получен $got"
	say "sha256: OK"

	# shellcheck disable=SC2086 # bins — список имён без пробелов
	tar -xzf "$tmp/$archive" -C "$tmp" $bins

	dir=$(install_dir)
	mkdir -p "$dir"
	# Через временное имя: запущенный старый бинарь не ломается на середине.
	for b in $bins; do
		cp "$tmp/$b" "$dir/.$b.new"
		chmod 0755 "$dir/.$b.new"
		mv -f "$dir/.$b.new" "$dir/$b"
	done

	main_bin=${bins%% *}
	if [ "$main_bin" = "$BINARY" ]; then
		say "Установлено: $dir/$BINARY (и alias $dir/$LEGACY_ALIAS до v2.0)"
	else
		say "Установлено: $dir/$LEGACY_ALIAS"
	fi
	case ":$PATH:" in
	*":$dir:"*) ;;
	*) say "Каталога $dir нет в PATH. Добавьте в профиль оболочки: export PATH=\"$dir:\$PATH\"" ;;
	esac
	"$dir/$main_bin" version >&2 || true
	# Релиз до переименования автодополнения под именем evo не даёт.
	if [ "$main_bin" = "$BINARY" ]; then
		install_completions "$dir/$BINARY"
	fi
}

main "$@"
