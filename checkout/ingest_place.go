package checkout

// The in-place step that brings a fetch's staged cache into a place. The host plans
// the ingest (planIngest) and streams each planned cache as one tar (writeIngestCacheTar)
// into IngestScript, which runs in the place through the container's Exec, as the
// place's user, with the image's PATH. The script never follows a link: it renames
// a directory whole only when the place has none at that path, merges into a real
// directory, and replaces a file or link only where the entry says to replace. The
// design is docs/checkout.md, Fetch.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// IngestScript brings one planned cache into the place: it reads the cache's tar
// on its standard input (writeIngestCacheTar), extracts it into a temporary
// directory under the place, and applies its entries in order. Its arguments are
// IngestArgs: the cache's place path, then a token of 16 lowercase hex digits that
// names the temporary directory, .agentworkspace-ingest-<token>, which must not
// exist.
//
// Each line of the entries file is "k <rel>" or "r <rel>", the entry's path relative
// to the cache, and the script takes src as data/<rel> in the temporary directory
// and dst as <place>/<rel>. A directory whose source is a real directory moves whole
// when dst is absent (neither a link nor anything else), merges when dst is a real
// directory, and is skipped otherwise. A skipped or moved directory skips every
// later line under it, since its entries are contiguous. A file or link moves when
// dst is absent; when dst is a link and the entry replaces, the link is removed
// first; when dst is a regular file and the entry replaces, it is overwritten; any
// other case is a skip. The script tests -L before -e and -d, so no link is
// followed. A line that is not of that form, or whose path is not clean, relative
// and inside the cache, is skipped.
//
// The script sets no PATH of its own: it runs with the PATH the place's Exec gives,
// which holds tar, mv, rm and mkdir. It prints one line, "moved N skipped M", and
// exits 0 when every move it tried worked, 2 for bad arguments, 3 when tar is not on
// the PATH, 4 when the place path is a link, 5 when the place or the temporary
// directory cannot be made, 6 when the tar does not extract or lacks its entries or
// its end (a stream cut short installs nothing), and 7 after a move that failed. It
// removes its temporary directory on every exit after it made one, and never touches
// what the place holds beyond the entries it applies.
const IngestScript = `umask 022
cd / || exit 2
command -v tar >/dev/null 2>&1 || exit 3
p=${1-}
token=${2-}
case $p in
/*) ;;
*) exit 2 ;;
esac
case $token in
'' | *[!0-9a-f]*) exit 2 ;;
esac
if [ -L "$p" ]; then
	exit 4
fi
mkdir -p "$p" || exit 5
tmp="$p/.agentworkspace-ingest-$token"
mkdir "$tmp" || exit 5
if ! tar -xf - -C "$tmp"; then
	rm -rf "$tmp"
	exit 6
fi
[ -f "$tmp/end" ] && [ ! -L "$tmp/end" ] || { rm -rf "$tmp"; exit 6; }
if [ -L "$tmp/entries" ] || [ ! -f "$tmp/entries" ]; then
	rm -rf "$tmp"
	exit 6
fi
moved=0
skipped=0
failed=0
skip=
while IFS= read -r line || [ -n "$line" ]; do
	case $line in
	'k '* | 'r '*) ;;
	*)
		skipped=$((skipped + 1))
		continue
		;;
	esac
	kind=${line%% *}
	rel=${line#* }
	case $rel in
	'' | /* | */ | *//* | . | ./* | */. | */./* | .. | ../* | */.. | */../*)
		skipped=$((skipped + 1))
		continue
		;;
	esac
	if [ -n "$skip" ]; then
		case $rel in
		"$skip"/*) continue ;;
		esac
	fi
	src="$tmp/data/$rel"
	dst="$p/$rel"
	if [ ! -L "$src" ] && [ -d "$src" ]; then
		if [ ! -L "$dst" ] && [ ! -e "$dst" ]; then
			if mv "$src" "$dst"; then
				moved=$((moved + 1))
			else
				failed=1
			fi
			skip=$rel
		elif [ ! -L "$dst" ] && [ -d "$dst" ]; then
			:
		else
			skipped=$((skipped + 1))
			skip=$rel
		fi
		continue
	fi
	if [ ! -L "$dst" ] && [ ! -e "$dst" ]; then
		if mv "$src" "$dst"; then
			moved=$((moved + 1))
		else
			failed=1
		fi
	elif [ "$kind" = r ] && [ -L "$dst" ]; then
		if rm -f "$dst" && mv "$src" "$dst"; then
			moved=$((moved + 1))
		else
			failed=1
		fi
	elif [ "$kind" = r ] && [ ! -L "$dst" ] && [ -f "$dst" ]; then
		if mv -f "$src" "$dst"; then
			moved=$((moved + 1))
		else
			failed=1
		fi
	else
		skipped=$((skipped + 1))
	fi
done < "$tmp/entries"
if ! rm -rf "$tmp"; then
	failed=1
fi
printf 'moved %s skipped %s\n' "$moved" "$skipped"
if [ "$failed" -ne 0 ]; then
	exit 7
fi
exit 0
`

// IngestArgs are the arguments of IngestScript: the cache's place path, and the
// token that names the script's temporary directory (ingestToken).
func IngestArgs(placePath, token string) []string {
	return []string{placePath, token}
}

// ingestToken is a new token for one in-place step: 8 random bytes from crypto/rand,
// as 16 lowercase hex digits.
func ingestToken() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("checkout: the ingest token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}
