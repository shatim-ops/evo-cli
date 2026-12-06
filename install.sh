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
	[ -f "$1" ] && [ -r "$1" ] && [ -s "$1" ] || return 1
	if command -v sha256sum >/dev/null 2>&1; then
		so_line=$(sha256sum <"$1") || return 1
		so_sum=${so_line%% *}
	elif command -v shasum >/dev/null 2>&1; then
		so_line=$(shasum -a 256 <"$1") || return 1
		so_sum=${so_line%% *}
	elif command -v openssl >/dev/null 2>&1; then
		so_line=$(openssl dgst -sha256 <"$1") || return 1
		so_sum=${so_line##* }
	else
		die "нужен sha256sum или shasum"
	fi
	so_sum=${so_sum#\\}
	case "$so_sum" in
	*[A-F]*) so_sum=$(printf '%s' "$so_sum" | tr 'A-F' 'a-f') ;;
	esac
	case "${#so_sum}" in
	64) ;;
	*) return 1 ;;
	esac
	case "$so_sum" in
	*[!0-9a-f]*) return 1 ;;
	esac
	printf '%s\n' "$so_sum"
}

install_dir() {
	id_dir=${INSTALL_DIR:-}
	if [ -z "$id_dir" ]; then
		if [ "$(id -u)" -eq 0 ]; then id_dir=/usr/local/bin; else id_dir="$HOME/.local/bin"; fi
	fi
	printf '%sx' "$id_dir"
}

# has_bash_completion: установлен ли пакет bash-completion (без него bash
# каталог ~/.local/share/bash-completion/completions не читает). Пользовательские
# профили в $HOME проверяются независимо от пользовательского XDG_DATA_DIRS.
has_bash_completion() {
	bc_state=${XDG_STATE_HOME:-$HOME/.local/state}
	for bc_home_f in \
		"$HOME/.nix-profile/share/bash-completion/bash_completion" \
		"${bc_state%/}/nix/profile/share/bash-completion/bash_completion" \
		"${XDG_DATA_HOME:-$HOME/.local/share}/bash-completion/bash_completion"; do
		[ -r "$bc_home_f" ] && return 0
	done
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
		bc_rest="${bc_rest}/opt/homebrew/share:/opt/local/share:"
	fi
	while [ -n "$bc_rest" ]; do
		bc_dir=${bc_rest%%:*}
		bc_rest=${bc_rest#*:}
		[ -n "$bc_dir" ] && [ -r "${bc_dir%/}/bash-completion/bash_completion" ] && return 0
	done
	return 1
}

# canon_dir dir: физический путь существующего каталога без символических
# ссылок в переменной CD_OUT (сохраняет завершающие переводы строки в имени).
canon_dir() {
	[ -d "$1" ] || return 1
	cd_nl='
'
	cd_px=$(cd -P -- "$1" 2>/dev/null && pwd -P && printf x) || return 1
	CD_OUT=${cd_px%"${cd_nl}x"}
}

# canon_path_dir path: физический путь существующего или будущего каталога в
# переменной CPD_OUT (для ещё не созданных подкаталогов разрешается ближайший
# существующий предок без потери завершающих переводов строки).
canon_path_dir() {
	cpd_cur=${1:-}
	case "$cpd_cur" in
	/*) ;;
	*) return 1 ;;
	esac
	while [ "$cpd_cur" != / ] && [ "${cpd_cur%/}" != "$cpd_cur" ]; do
		cpd_cur=${cpd_cur%/}
	done
	cpd_rel=""
	while [ ! -e "$cpd_cur" ] && [ ! -L "$cpd_cur" ]; do
		cpd_base=${cpd_cur##*/}
		cpd_parent=${cpd_cur%/*}
		[ -n "$cpd_parent" ] || cpd_parent=/
		[ "$cpd_parent" != "$cpd_cur" ] || return 1
		cpd_rel="/${cpd_base}${cpd_rel}"
		cpd_cur=$cpd_parent
		while [ "$cpd_cur" != / ] && [ "${cpd_cur%/}" != "$cpd_cur" ]; do
			cpd_cur=${cpd_cur%/}
		done
	done
	[ -d "$cpd_cur" ] || return 1
	canon_dir "$cpd_cur" || return 1
	CPD_OUT="${CD_OUT%/}${cpd_rel}"
}

# zsh_plugin_path path: путь указывает на каталог менеджера плагинов zsh.
zsh_plugin_path() {
	case "${1%/}/" in
	*/plugins/* | */.oh-my-zsh/* | */.zim/* | */.zplug/* | */.zinit/* | */.zi/* | */.antigen/* | */.antidote/*)
		return 0
		;;
	esac
	return 1
}

# is_zsh_plugin_dir dir: исходный или канонический физический путь каталога
# ведёт в каталог стороннего плагина zsh.
is_zsh_plugin_dir() {
	[ -n "${1:-}" ] || return 1
	if zsh_plugin_path "$1"; then
		return 0
	fi
	canon_path_dir "$1" || return 0
	zsh_plugin_path "$CPD_OUT"
}

# zsh_own_dir_at cand home conf data zdot: проверка пути cand относительно
# заданных базовых каталогов home, conf, data и zdot (без каталогов плагинов и
# сторонних приложений).
zsh_own_dir_at() {
	zoa_cand=${1%/}
	zoa_home=${2%/}
	zoa_conf=${3%/}
	zoa_data=${4%/}
	zoa_dot=${5%/}
	[ -n "$zoa_cand" ] && [ -n "$zoa_home" ] || return 1
	if zsh_plugin_path "$zoa_cand"; then
		return 1
	fi
	case "$zoa_cand/" in
	*/.docker/*)
		return 1
		;;
	esac
	case "$zoa_cand" in
	"$zoa_home/.zfunc" | "$zoa_home/.zfuncs" | \
		"$zoa_home/.zsh/completions" | "$zoa_home/.zsh/functions" | "$zoa_home/.zsh/site-functions" | "$zoa_home/.zsh/.zfunc" | "$zoa_home/.zsh/.zfuncs")
		return 0
		;;
	esac
	if [ -n "$zoa_conf" ]; then
		case "$zoa_cand" in
		"$zoa_conf/zsh/completions" | "$zoa_conf/zsh/functions" | "$zoa_conf/zsh/site-functions" | "$zoa_conf/zsh/.zfunc" | "$zoa_conf/zsh/.zfuncs")
			return 0
			;;
		esac
	fi
	if [ -n "$zoa_data" ]; then
		case "$zoa_cand" in
		"$zoa_data/zsh/site-functions" | "$zoa_data/zsh/completions" | "$zoa_data/zsh/functions")
			return 0
			;;
		esac
	fi
	if [ -n "$zoa_dot" ]; then
		case "$zoa_dot" in
		"$zoa_home"/*)
			case "$zoa_cand" in
			"$zoa_dot/.zfunc" | "$zoa_dot/.zfuncs" | \
				"$zoa_dot/completions" | "$zoa_dot/functions" | "$zoa_dot/site-functions")
				return 0
				;;
			esac
			;;
		esac
	fi
	return 1
}

# zsh_target_dir_safe dir: целевой каталог автодополнения zsh допустим и по
# исходному, и по каноническому физическому пути (в том числе для резервного
# каталога zsh_site до его создания).
zsh_target_dir_safe() {
	[ -n "${1:-}" ] || return 1
	zd_conf=${XDG_CONFIG_HOME:-$HOME/.config}
	zd_data=${XDG_DATA_HOME:-$HOME/.local/share}
	zsh_own_dir_at "$1" "$HOME" "$zd_conf" "$zd_data" "${ZDOTDIR:-}" || return 1
	canon_path_dir "$1" || return 1
	zd_phys=$CPD_OUT
	if canon_path_dir "$HOME"; then zd_home_p=$CPD_OUT; else zd_home_p=${HOME%/}; fi
	if canon_path_dir "$zd_conf"; then zd_conf_p=$CPD_OUT; else zd_conf_p=""; fi
	if canon_path_dir "$zd_data"; then zd_data_p=$CPD_OUT; else zd_data_p=""; fi
	zd_dot_p=""
	if [ -n "${ZDOTDIR:-}" ] && canon_path_dir "$ZDOTDIR"; then
		zd_dot_p=$CPD_OUT
	fi
	zsh_own_dir_at "$zd_phys" "$zd_home_p" "$zd_conf_p" "$zd_data_p" "$zd_dot_p"
}

# zsh_own_dir dir: собственный доступный каталог автодополнения zsh в домашнем
# каталоге; проверяются и исходный путь, и разрешённый канонический путь (чтобы
# ссылка ~/.zfunc -> ~/.zsh/plugins/... не вела в каталог плагина).
zsh_own_dir() {
	[ -n "${1:-}" ] && [ -d "$1" ] && [ -w "$1" ] && zsh_target_dir_safe "$1"
}

# same_file_bytes f1 f2: побайтовое совпадение двух обычных (не ссылочных) файлов.
same_file_bytes() {
	[ ! -L "$1" ] && [ -f "$1" ] && [ ! -d "$1" ] || return 1
	[ ! -L "$2" ] && [ -f "$2" ] && [ ! -d "$2" ] || return 1
	if command -v cmp >/dev/null 2>&1; then
		cmp -s "$1" "$2"
	else
		sfb_a=$(sha256_of "$1") || return 1
		sfb_b=$(sha256_of "$2") || return 1
		[ "$sfb_a" = "$sfb_b" ]
	fi
}

# norm_state_path path: нормализовать абсолютный путь каталога состояния в
# переменной NSP_OUT без разыменования ссылок и без потери завершающих переводов
# строки (убрать повторяющиеся «/» и сегменты «.» в середине и в хвосте,
# отклонить символические ссылки и сегменты «..»).
norm_state_path() {
	NSP_OUT=""
	nsp_in=${1:-}
	case "$nsp_in" in
	/*) ;;
	*) return 1 ;;
	esac
	nsp_out=""
	nsp_rest=${nsp_in#/}
	nsp_depth=0
	while [ -n "$nsp_rest" ]; do
		case "$nsp_rest" in
		*/*)
			nsp_seg=${nsp_rest%%/*}
			nsp_rest=${nsp_rest#*/}
			;;
		*)
			nsp_seg=$nsp_rest
			nsp_rest=""
			;;
		esac
		case "$nsp_seg" in
		"" | ".") continue ;;
		"..") return 1 ;;
		esac
		nsp_depth=$((nsp_depth + 1))
		nsp_out="$nsp_out/$nsp_seg"
		if [ "$nsp_depth" -ge 2 ] && [ -L "$nsp_out" ]; then
			return 1
		fi
	done
	[ -n "$nsp_out" ] || return 1
	[ ! -L "$nsp_out" ] || return 1
	NSP_OUT=$nsp_out
}

# manifest_matches file: обычный файл совпадает с контрольной суммой, записанной
# install.sh при установке этого файла (символические ссылки в пути состояния
# не читаются).
manifest_matches() {
	[ ! -L "$1" ] && [ -f "$1" ] && [ ! -d "$1" ] || return 1
	mm_raw=${XDG_STATE_HOME:-$HOME/.local/state}
	norm_state_path "$mm_raw" || return 1
	mm_parent=$NSP_OUT
	[ ! -L "$mm_parent" ] && [ -d "$mm_parent" ] || return 1
	mm_dir="$mm_parent/$BINARY"
	[ ! -L "$mm_dir" ] && [ -d "$mm_dir" ] || return 1
	mm_mf="$mm_dir/completions.sha256"
	[ ! -L "$mm_mf" ] && [ -f "$mm_mf" ] && [ ! -d "$mm_mf" ] || return 1
	mm_sum=$(sha256_of "$1") || return 1
	MM_SUM=$mm_sum MM_PATH=$1 awk '
		$1 == ENVIRON["MM_SUM"] && substr($0, length($1) + 2) == ENVIRON["MM_PATH"] { ok = 1; exit }
		END { exit(ok ? 0 : 1) }
	' "$mm_mf" 2>/dev/null
}

# manifest_record sum file: атомарно сохранить запись «sha256 путь» в манифесте
# (если родительский каталог состояния или подкаталог evo — символическая
# ссылка, запись пропускается).
manifest_record() {
	mr_sum=$1
	mr_path=$2
	mr_raw=${XDG_STATE_HOME:-$HOME/.local/state}
	norm_state_path "$mr_raw" || return 0
	mr_parent=$NSP_OUT
	[ ! -L "$mr_parent" ] || return 0
	if [ -e "$mr_parent" ] && [ ! -d "$mr_parent" ]; then
		return 0
	fi
	mr_dir="$mr_parent/$BINARY"
	[ ! -L "$mr_dir" ] || return 0
	if [ -e "$mr_dir" ] && [ ! -d "$mr_dir" ]; then
		return 0
	fi
	mr_mf="$mr_dir/completions.sha256"
	[ ! -L "$mr_mf" ] && [ ! -d "$mr_mf" ] || return 0
	if ! mkdir -p "$mr_dir" 2>/dev/null; then
		return 0
	fi
	norm_state_path "$mr_raw" || return 0
	mr_parent=$NSP_OUT
	[ ! -L "$mr_parent" ] && [ -d "$mr_parent" ] && [ ! -L "$mr_dir" ] && [ -d "$mr_dir" ] || return 0
	mr_tmp=$(mktemp "${mr_dir%/}/.comp.sha256.XXXXXX" 2>/dev/null) || return 0
	if [ -f "$mr_mf" ] && [ ! -L "$mr_mf" ]; then
		if ! MR_PATH=$mr_path awk 'substr($0, length($1) + 2) != ENVIRON["MR_PATH"] { print }' "$mr_mf" >"$mr_tmp" 2>/dev/null; then
			rm -f "$mr_tmp" 2>/dev/null
			return 0
		fi
	fi
	if printf '%s %s\n' "$mr_sum" "$mr_path" >>"$mr_tmp" 2>/dev/null &&
		chmod 0600 "$mr_tmp" 2>/dev/null &&
		mv -f "$mr_tmp" "$mr_mf" 2>/dev/null; then
		return 0
	fi
	rm -f "$mr_tmp" 2>/dev/null
	return 0
}

# manifest_remove_all: удалить манифест и пустой подкаталог состояния evo при
# --uninstall (не переходя по символическим ссылкам и не удаляя корневой
# каталог XDG_STATE_HOME пользователя).
manifest_remove_all() {
	mra_raw=${XDG_STATE_HOME:-$HOME/.local/state}
	norm_state_path "$mra_raw" || return 0
	mra_parent=$NSP_OUT
	mra_dir="$mra_parent/$BINARY"
	mra_mf="$mra_dir/completions.sha256"
	[ ! -L "$mra_parent" ] && [ ! -L "$mra_dir" ] && [ ! -L "$mra_mf" ] || return 0
	[ -d "$mra_parent" ] && [ -d "$mra_dir" ] || return 0
	if [ -f "$mra_mf" ] && [ ! -d "$mra_mf" ]; then
		rm -f "$mra_mf"
	fi
	if [ ! -L "$mra_dir" ] && [ -d "$mra_dir" ]; then
		if rmdir "$mra_dir" 2>/dev/null; then :; fi
	fi
}

# Файлы автодополнения evo, по строке «оболочка путь»: только для реально
# установленных в PATH оболочек туда, где оболочка их находит без правки
# конфигов. Установка пишет их, повторная — перезаписывает свои файлы,
# --uninstall убирает; чужих файлов скрипт не трогает.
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
		# $fpath добавляет блок ~/.zshrc (zshrc_block), если сам резервный путь
		# не ведёт символической ссылкой в каталог стороннего плагина.
		if [ -z "$zdir" ]; then
			zsite=$(zsh_site)
			if zsh_target_dir_safe "$zsite"; then
				zdir=$zsite
			fi
		fi
		if [ -n "$zdir" ]; then
			cf_out="${cf_out}zsh $zdir/_$BINARY$cf_nl"
		fi
	fi
	if [ -n "$cf_out" ]; then
		if ! printf '%s' "$cf_out" 2>/dev/null; then
			return 0
		fi
	fi
}

# zsh_site: каталог _evo, когда в $fpath нет своего каталога zsh в домашнем.
zsh_site() {
	printf '%s\n' "${XDG_DATA_HOME:-$HOME/.local/share}/zsh/site-functions"
}

# Метки блока evo в ~/.zshrc: по ним повторная установка заменяет блок, а
# --uninstall его убирает; строки вне меток скрипт не трогает.
ZSHRC_BEGIN="# >>> evo: автодополнение (install.sh; убрать: install.sh --uninstall; не трогать: EVO_ZSHRC=0) >>>"
ZSHRC_END="# <<< evo <<<"

# sh_quote str: одинарное экранирование произвольной строки для sh и zsh
# (буквальные $, `, ", \ и пробелы в пути не раскрываются повторно).
sh_quote() {
	sq_s=$1
	sq_q="'"
	sq_out=""
	while :; do
		case "$sq_s" in
		*"$sq_q"*)
			sq_out="${sq_out}${sq_s%%"$sq_q"*}${sq_q}\\${sq_q}${sq_q}"
			sq_s=${sq_s#*"$sq_q"}
			;;
		*)
			sq_out="${sq_out}${sq_s}"
			break
			;;
		esac
	done
	printf "'%s'" "$sq_out"
}

# zshrc_lines dir: строки, которые добавляют dir в $fpath и подключают
# _evo — после compinit человека (compdef) или своим compinit.
zshrc_lines() {
	zl_home=${HOME%/}
	case $1 in
	"$zl_home"/*)
		if [ -n "$zl_home" ]; then
			zl_rel=${1#"$zl_home"}
			# shellcheck disable=SC2016 # $HOME раскрывает zsh при чтении ~/.zshrc; хвост экранирован одинарными кавычками
			d="\"\$HOME\"$(sh_quote "$zl_rel")"
		else
			d=$(sh_quote "$1")
		fi
		;;
	*)
		d=$(sh_quote "$1")
		;;
	esac
	# shellcheck disable=SC2016 # $fpath раскрывает zsh
	printf 'fpath=(%s $fpath)\n' "$d"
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

# zshrc_block installed_files: для подтверждённого файла _evo в zsh_site —
# блок в конце ~/.zshrc, который добавляет каталог в $fpath; повторная
# установка заменяет блок. EVO_ZSHRC=0 или символьная ссылка ~/.zshrc (в том
# числе когда _evo лежит в другом каталоге $fpath, например ~/.zfunc) — файл
# не трогать, напечатать строки для ручного подключения.
zshrc_block() {
	command -v zsh >/dev/null 2>&1 || return 0
	zb_files=${1:-}
	zb_zfile=""
	if [ -n "$zb_files" ]; then
		while IFS=' ' read -r zb_sh zb_path; do
			if [ "$zb_sh" = zsh ] && [ -n "$zb_path" ]; then
				zb_zfile=$zb_path
				break
			fi
		done <<EOF
$zb_files
EOF
	fi
	[ -n "$zb_zfile" ] && [ ! -L "$zb_zfile" ] && [ -f "$zb_zfile" ] && [ ! -d "$zb_zfile" ] || return 0
	zb_dir=${zb_zfile%/*}
	[ -n "$zb_dir" ] || zb_dir=/
	site=$(zsh_site)
	case "${SHELL:-}" in */zsh) ;; *) return 0 ;; esac
	rc="${ZDOTDIR:-$HOME}/.zshrc"
	if [ "$zb_dir" != "$site" ]; then
		if [ -L "$rc" ]; then
			say "Автодополнение zsh: $rc — символьная ссылка, файл не тронут; при необходимости добавьте в конфигурацию zsh строки:"
			print_zshrc_lines "$zb_dir"
		fi
		return 0
	fi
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
# сбой не мешает установке. Список оболочек считается один раз; успех и
# настройка ~/.zshrc выполняются только после подтверждённой записи обычного
# файла.
install_completions() {
	bin=$1
	ic_nl='
'
	ic_files=$(completion_files)
	ic_installed=""
	ic_gen_dir=$(mktemp -d)
	if [ -n "$ic_files" ]; then
		while IFS=' ' read -r sh file; do
			[ -n "$sh" ] || continue
			if [ -d "$file" ]; then
				say "автодополнение $sh не установлено ($file): по этому пути находится каталог"
				continue
			fi
			if [ -L "$file" ] || { [ -e "$file" ] && [ ! -f "$file" ]; }; then
				say "автодополнение $sh не установлено ($file): существующий файл создан не evo и не перезаписан"
				continue
			fi
			ic_gen="$ic_gen_dir/$sh"
			if ! ic_err=$("$bin" completion "$sh" 2>&1 >"$ic_gen") || [ ! -s "$ic_gen" ]; then
				rm -f "$ic_gen"
				if [ -n "$ic_err" ]; then
					say "автодополнение $sh не установлено ($file): $ic_err"
				else
					say "автодополнение $sh не установлено: $file"
				fi
				continue
			fi
			if [ -f "$file" ] && ! same_file_bytes "$file" "$ic_gen" && ! manifest_matches "$file"; then
				say "автодополнение $sh не установлено ($file): существующий файл создан не evo и не перезаписан"
				continue
			fi
			ic_dir=${file%/*}
			[ -n "$ic_dir" ] || ic_dir=/
			ic_tmp=""
			ic_ok=0
			ic_err=""
			if ! ic_err=$(mkdir -p "$ic_dir" 2>&1); then
				ic_ok=0
			elif [ "$sh" = zsh ] && ! zsh_own_dir "$ic_dir"; then
				ic_err="целевой каталог ведёт в сторонний каталог или недоступен"
			elif ! ic_tmp=$(mktemp "${ic_dir%/}/.${BINARY}.comp.XXXXXX" 2>&1); then
				ic_err=$ic_tmp
				ic_tmp=""
			elif ic_err=$( {
				[ ! -L "$ic_tmp" ] && [ -f "$ic_tmp" ] &&
					cp "$ic_gen" "$ic_tmp" &&
					[ -s "$ic_tmp" ] &&
					chmod 0644 "$ic_tmp" &&
					[ ! -d "$file" ] && [ ! -L "$file" ] &&
					mv -f "$ic_tmp" "$file" &&
					[ ! -L "$file" ] && [ -f "$file" ] && [ ! -d "$file" ]
			} 2>&1 ); then
				ic_ok=1
				ic_tmp=""
			fi
			if [ "$ic_ok" = 1 ]; then
				if ic_sum=$(sha256_of "$file" 2>/dev/null); then
					manifest_record "$ic_sum" "$file"
				fi
				say "Автодополнение $sh: $file"
				ic_installed="${ic_installed}${sh} ${file}${ic_nl}"
			else
				if [ -n "$ic_tmp" ] && { [ -f "$ic_tmp" ] || [ -L "$ic_tmp" ]; }; then
					if ! rm -f "$ic_tmp" 2>/dev/null; then
						say "install.sh: не удалось удалить временный файл $ic_tmp"
					fi
				fi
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
	rm -rf "$ic_gen_dir"
	if command -v zsh >/dev/null 2>&1; then
		case "$ic_nl$ic_files$ic_nl" in
		*"${ic_nl}zsh "*) ;;
		*)
			say "автодополнение zsh не установлено ($(zsh_site)/_$BINARY): резервный каталог ведёт в сторонний каталог или недоступен"
			;;
		esac
	fi
	# Строки для профиля — с полным путём: каталога установки может не быть
	# в PATH, и профиль не должен падать на «evo: command not found».
	zshrc_block "$ic_installed"
	if command -v pwsh >/dev/null 2>&1; then
		say "Автодополнение PowerShell: добавьте в \$PROFILE строку  $bin completion powershell | Out-String | Invoke-Expression"
	fi
	case "$ic_nl$ic_installed$ic_nl" in
	*"${ic_nl}bash "*)
		say "bash: автодополнение подхватит пакет bash-completion в новой оболочке"
		;;
	*)
		case "${SHELL:-}" in
		*/bash)
			if command -v bash >/dev/null 2>&1 && ! has_bash_completion; then
				say "bash: пакет bash-completion не найден — файл автодополнения не установлен; установите пакет"
			fi
			;;
		esac
		;;
	esac
}

# is_legacy_cobra_zsh file: точное совпадение контрольной суммы sha256 с
# неизменённым выводом evo completion zsh выпусков v1.5–v1.6 (7640 байт) или
# v1.7–v1.9 (7840 байт), выпущенных до появления манифеста completions.sha256.
# Любая пользовательская правка меняет sha256 и оставляет файл нетронутым.
is_legacy_cobra_zsh() {
	[ ! -L "$1" ] && [ -f "$1" ] && [ ! -d "$1" ] || return 1
	ilcz_sum=$(sha256_of "$1") || return 1
	case "$ilcz_sum" in
	1a663a17448fababc20ed29270b212df3f59239533230e0d5e2dfbbd2a672df6 | \
		c25a7722c65cd29e35f9b4f6df587029eb4d3a63c8b8c9c509265f7474867321)
		return 0
		;;
	esac
	return 1
}

# is_evo_owned_completion sh file ref_dir: обычный (не ссылочный) файл
# автодополнения совпадает байт в байт со свежесгенерированным выводом
# установленного evo completion <sh> или сохранён с той же суммой sha256 в
# манифесте install.sh (а для устаревшего ~/.docker/completions/_evo — также
# распознаётся сгенерированный скрипт прежнего выпуска evo). Каталоги сторонних
# плагинов zsh (включая символические ссылки на них) никогда не затрагиваются.
is_evo_owned_completion() {
	ieo_sh=$1
	ieo_file=$2
	ieo_ref_dir=${3:-}
	[ ! -L "$ieo_file" ] && [ -f "$ieo_file" ] && [ ! -d "$ieo_file" ] || return 1
	if [ "$ieo_sh" = zsh ]; then
		ieo_dir=${ieo_file%/*}
		[ -n "$ieo_dir" ] || ieo_dir=/
		if is_zsh_plugin_dir "$ieo_dir"; then
			return 1
		fi
		if [ "$ieo_file" = "$HOME/.docker/completions/_$BINARY" ]; then
			[ ! -L "$HOME/.docker" ] && [ ! -L "$ieo_dir" ] && [ -d "$ieo_dir" ] || return 1
			if [ -n "$ieo_ref_dir" ] && [ -s "$ieo_ref_dir/$ieo_sh" ] && same_file_bytes "$ieo_file" "$ieo_ref_dir/$ieo_sh"; then
				return 0
			fi
			if manifest_matches "$ieo_file"; then
				return 0
			fi
			is_legacy_cobra_zsh "$ieo_file"
			return $?
		fi
		if [ -L "$ieo_dir" ] && ! zsh_own_dir "$ieo_dir"; then
			return 1
		fi
	fi
	if [ -n "$ieo_ref_dir" ] && [ -s "$ieo_ref_dir/$ieo_sh" ] && same_file_bytes "$ieo_file" "$ieo_ref_dir/$ieo_sh"; then
		return 0
	fi
	manifest_matches "$ieo_file"
}

# remove_evo_completion sh file ref_dir: удалить файл автодополнения, только
# если он без изменений принадлежит evo (ручные и доработанные пользователем
# скрипты и ссылки не трогаются).
remove_evo_completion() {
	rc_sh=$1
	rc_file=$2
	rc_ref=${3:-}
	[ -n "$rc_file" ] || return 0
	if is_evo_owned_completion "$rc_sh" "$rc_file" "$rc_ref"; then
		rm -f "$rc_file"
		say "Удалено: $rc_file"
	fi
}

uninstall() {
	dir=$(install_dir)
	dir=${dir%x}
	un_ref_dir=$(mktemp -d)
	if [ ! -L "$dir/$BINARY" ] && [ -f "$dir/$BINARY" ] && [ -x "$dir/$BINARY" ]; then
		for un_sh in fish bash zsh; do
			if ! "$dir/$BINARY" completion "$un_sh" >"$un_ref_dir/$un_sh" 2>/dev/null || [ ! -s "$un_ref_dir/$un_sh" ]; then
				rm -f "$un_ref_dir/$un_sh"
			fi
		done
	fi
	for b in "$BINARY" "$LEGACY_ALIAS"; do
		if [ -e "$dir/$b" ] || [ -L "$dir/$b" ]; then
			rm -f "$dir/$b"
			say "Удалено: $dir/$b"
		fi
	done
	un_files=$(completion_files)
	if [ -n "$un_files" ]; then
		while IFS=' ' read -r un_sh file; do
			[ -n "$un_sh" ] || continue
			remove_evo_completion "$un_sh" "$file" "$un_ref_dir"
		done <<EOF
$un_files
EOF
	fi
	if command -v zsh >/dev/null 2>&1; then
		# shellcheck disable=SC2016 # $fpath раскрывает zsh
		un_zfpath=$(zsh -c 'for d in $fpath; do print -r -- "$d"; done' 2>/dev/null </dev/null) || un_zfpath=""
		if [ -n "$un_zfpath" ]; then
			while IFS= read -r un_zd; do
				case "$un_zd" in
				"$HOME"/*) remove_evo_completion zsh "${un_zd%/}/_$BINARY" "$un_ref_dir" ;;
				esac
			done <<EOF
$un_zfpath
EOF
		fi
	fi
	data=${XDG_DATA_HOME:-$HOME/.local/share}
	conf=${XDG_CONFIG_HOME:-$HOME/.config}
	for file in \
		"$conf/fish/completions/$BINARY.fish" \
		"$HOME/.config/fish/completions/$BINARY.fish"; do
		remove_evo_completion fish "$file" "$un_ref_dir"
	done
	for file in \
		"$data/bash-completion/completions/$BINARY" \
		"$HOME/.local/share/bash-completion/completions/$BINARY"; do
		remove_evo_completion bash "$file" "$un_ref_dir"
	done
	for file in \
		"$(zsh_site)/_$BINARY" \
		"$HOME/.local/share/zsh/site-functions/_$BINARY" \
		"$HOME/.zfunc/_$BINARY" \
		"$HOME/.zfuncs/_$BINARY" \
		"$HOME/.zsh/completions/_$BINARY" \
		"$HOME/.zsh/functions/_$BINARY" \
		"$HOME/.docker/completions/_$BINARY"; do
		remove_evo_completion zsh "$file" "$un_ref_dir"
	done
	rm -rf "$un_ref_dir"
	manifest_remove_all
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
	[ -s "$tmp/$archive" ] || die "скачанный архив $archive пуст"
	got=$(sha256_of "$tmp/$archive") || die "не удалось вычислить sha256 архива $archive"
	[ "$want" = "$got" ] || die "sha256 не совпал: ожидался $want, получен $got"
	say "sha256: OK"

	# shellcheck disable=SC2086 # bins — список имён без пробелов
	tar -xzf "$tmp/$archive" -C "$tmp" $bins || die "не удалось распаковать $archive (архив повреждён или пуст)"
	for b in $bins; do
		[ ! -L "$tmp/$b" ] && [ -f "$tmp/$b" ] && [ -s "$tmp/$b" ] || die "в архиве $archive отсутствует или пуст бинарь $b"
	done

	dir=$(install_dir)
	dir=${dir%x}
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
