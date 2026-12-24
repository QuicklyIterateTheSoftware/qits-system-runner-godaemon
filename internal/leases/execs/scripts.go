// Code ported verbatim from LeaseExecs.java's text blocks; do not edit by hand
// without changing the Java the same way. Go's own: Runs, and what States and
// Wait say of the file cut (qits-5199).

package execs

// Inner is LeaseExecs.INNER.
const Inner = `d=$1; wd=$2; s=$3; shift 3
umask 022
oom() {
  v=0
  if [ -r /sys/fs/cgroup/memory.events ]; then
    while read -r k c; do [ "$k" = oom_kill ] && v=$c; done < /sys/fs/cgroup/memory.events
  fi
  echo "$v"
}
if cd "$wd" 2>>"$d/log"; then
  "$@" </dev/null >>"$d/log" 2>&1
  rc=$?
else
  echo "qits: cannot enter $wd" >>"$d/log"
  rc=126
fi
[ -z "$s" ] || rm -rf -- "$s"
printf '%s %s\n' "$rc" "$(oom)" > "$d/exit.tmp" && chmod 0644 "$d/exit.tmp" \
  && mv "$d/exit.tmp" "$d/exit"
`

// markFn is LeaseExecs.MARK.
const markFn = `mark() {
  mark=$(exec 2>/dev/null; tr '\012\000' '\040\012' < "/proc/$1/environ" \
    | sed -n '/^QITS_EXEC_DIR=/{s///p;q;}')
}
`

// napFn is LeaseExecs.NAP.
const napFn = `clock() { read -r up _ < /proc/uptime; up=${up%.*}${up#*.}; }
within() { clock; [ "$((up - from))" -lt "$(($1 * 100))" ]; }
nap() { sleep 0.2 2>/dev/null || sleep 1; }
`

// Start is LeaseExecs.START.
const Start = `inner=$1; d=$2; s=$3; cg=$4; shift 4
umask 077
dec() { printf '%s' "$1" | base64 -d && printf x; }
sd=
fail() { [ -z "$sd" ] || rm -rf -- "$sd"; exit "$1"; }
shm() {
  [ -z "$sd" ] || return 0
  p=${s%/*}; m=; t=
  while read -r _ mp fs _; do
    case $p/ in
      "${mp%/}"/*) if [ "${#mp}" -ge "${#m}" ]; then m=$mp; t=$fs; fi ;;
    esac
  done < /proc/mounts
  if [ "$t" != tmpfs ]; then
    echo "qits: $p is not a tmpfs (${t:-no filesystem}), so a secret file would reach a disk" >&2
    exit 73
  fi
  mkdir "$s" || exit 71
  sd=$s
  chmod 0700 "$sd" || fail 74
}
wd=/
set --
while IFS= read -r line; do
  case $line in
    '@w '*) v=$(dec "${line#@w }") || fail 72; wd=${v%x} ;;
    '@a '*) v=$(dec "${line#@a }") || fail 72; set -- "$@" "${v%x}" ;;
    '@u '*) unset "${line#@u }" ;;
    '@s '*)
      l=${line#@s }; k=${l%%=*}
      v=$(dec "${l#*=}") || fail 72
      shm
      ( umask 0377; printf '%s' "${v%x}" > "$sd/$k" ) || fail 74
      v=
      unset "$k"
      export "${k}_FILE=$sd/$k" ;;
    *) v=$(dec "${line#*=}") || fail 72; export "${line%%=*}=${v%x}" ;;
  esac
done
mkdir "$d" || fail 71
chmod 0711 "$d"
v=0
if [ -r /sys/fs/cgroup/memory.events ]; then
  while read -r k c; do [ "$k" = oom_kill ] && v=$c; done < /sys/fs/cgroup/memory.events
fi
echo "$v" > "$d/oom0" && chmod 0644 "$d/oom0"
if [ -r "$cg/memory.max" ]; then
  read -r v < "$cg/memory.max"
  echo "$v" > "$d/limit" && chmod 0644 "$d/limit"
fi
: > "$d/log"
export "QITS_EXEC_DIR=$d"
if command -v setsid >/dev/null 2>&1; then
  setsid sh -c "$inner" qits-exec-run "$d" "$wd" "$sd" "$@" </dev/null >/dev/null 2>&1 &
else
  set -m 2>/dev/null
  sh -c "$inner" qits-exec-run "$d" "$wd" "$sd" "$@" </dev/null >/dev/null 2>&1 &
fi
echo $! > "$d/pid.tmp" && chmod 0644 "$d/pid.tmp" && mv "$d/pid.tmp" "$d/pid"
`

// States is LeaseExecs.STATES.
const States = `p=$1; shift
ended() {
  [ -f "$d/exit" ] && [ ! -L "$d/exit" ] || return 1
  rc=; o1=
  read -r rc o1 _ < "$d/exit"
  case "$rc" in ''|*[!0-9]*) return 1 ;; esac
  o0=0
  [ -f "$d/oom0" ] && [ ! -L "$d/oom0" ] && read -r o0 _ < "$d/oom0"
  cut=
  [ -f "$d/cut" ] && [ ! -f "$d/cancelled" ] && cut=' cut'
  echo "$id $u EXITED $rc ${o0:-0} ${o1:-0}$cut"
}
for id in "$@"; do
  d=$p$id
  [ -d "$d" ] && [ ! -L "$d" ] || continue
  set -- $(ls -ldn "$d")
  u=$3
  if ended; then
    :
  elif [ -f "$d/cancelled" ]; then
    echo "$id $u CANCELLED"
  elif [ ! -f "$d/pid" ] || [ -L "$d/pid" ]; then
    echo "$id $u RUNNING"
  else
    pid=
    read -r pid _ < "$d/pid"
    case "$pid" in
      ''|*[!0-9]*) echo "$id $u FAILED" ;;
      *)
        if [ -d "/proc/$pid" ]; then
          echo "$id $u RUNNING"
        elif ended; then
          :
        elif [ -f "$d/cancelled" ]; then
          echo "$id $u CANCELLED"
        else
          echo "$id $u FAILED"
        fi ;;
    esac
  fi
done
`

// Runs is the commands that run, and marks each with the file cut when $2 is
// not empty. As in States, one without a pid yet runs.
const Runs = `p=$1; cut=$2
for d in "$p"*; do
  [ -d "$d" ] && [ ! -L "$d" ] && [ ! -f "$d/exit" ] && [ ! -f "$d/cancelled" ] || continue
  if [ -f "$d/pid" ]; then
    read -r pid _ < "$d/pid"
    case "$pid" in ''|*[!0-9]*) continue ;; esac
    [ -d "/proc/$pid" ] || continue
  fi
  [ -z "$cut" ] || : > "$d/cut"
  echo "runs ${d#"$p"}"
done
echo done
`

// Page is LeaseExecs.PAGE.
const Page = `f=$1/log
[ -f "$f" ] || exit 3
wc -c < "$f"
tail -c +$(($2 + 1)) "$f" | head -c "$3" | base64
`

// scanFn is LeaseExecs.SCAN.
const scanFn = markFn + `scan() {
  rp=') '; all=
  for f in /proc/[0-9]*/stat; do
    { read -r l < "$f"; } 2>/dev/null || continue
    f=${f#/proc/}
    set -- ${l##*"$rp"}
    case $1 in Z|X) [ "${18:-0}" -gt 1 ] || continue ;; esac
    all="$all ${f%/stat}:$2:$3:$4:${20}"
  done
  was=$known; known=' '; more=1
  while [ -n "$more" ]; do
    more=
    for e in $all; do
      q=${e%%:*}; t=${e##*:}; r=${e#*:}
      pp=${r%%:*}; r=${r#*:}; pg=${r%%:*}; r=${r#*:}; ss=${r%%:*}
      case $known in *" $q:$t "*) continue ;; esac
      if [ "$pg" != "$lead" ] && [ "$ss" != "$lead" ]; then
        case $was in
          *" $q:$t "*) ;;
          *) case $known in *" $pp:"*) ;; *) continue ;; esac ;;
        esac
      fi
      known="$known$q:$t "; more=1
    done
    [ -z "$more" ] || continue
    for e in $all; do
      q=${e%%:*}; t=${e##*:}
      case "$known$plain" in *" $q:$t "*) continue ;; esac
      mark "$q"
      if [ "$mark" = "$d" ] && [ "$q" != 1 ]; then
        known="$known$q:$t "; more=1
      else
        plain="$plain$q:$t "
      fi
    done
  done
  out=
  for e in $all; do
    q=${e%%:*}; r=${e#*:}; r=${r#*:}
    case $known in *" $q:${e##*:} "*) [ "${r%%:*}" = "$lead" ] || out="$out $q" ;; esac
  done
}
`

// Cancel is LeaseExecs.CANCEL.
const Cancel = scanFn + napFn + `d=$1; grace=$2; s=$3; settle=$4
[ -d "$d" ] || exit 3
trap 'rm -rf -- "$s"' EXIT
[ -f "$d/exit" ] && exit 0
[ -f "$d/pid" ] || exit 0
lead=$(cat "$d/pid")
: > "$d/cancelled"
known=' '; plain=' '
[ -f "$d/procs" ] && read -r known < "$d/procs" && known=" $known "
note() { scan; echo "$known" > "$d/procs.tmp" && mv "$d/procs.tmp" "$d/procs"; }
send() {
  kill -s "$1" -- "-$lead" 2>/dev/null
  for q in $out; do kill -s "$1" "$q" 2>/dev/null; done
}
clock; from=$up
note
send TERM
while note; [ "$known" != ' ' ] && within "$grace"; do nap; done
if [ "$known" != ' ' ]; then
  clock; from=$up
  send KILL
  nap
  while note; [ "$known" != ' ' ] && within "$settle"; do send KILL; nap; done
fi
if [ "$known" = ' ' ]; then
  : > "$d/gone"
else
  set -- $known
  echo "left $#"
fi
exit 0
`

// Shrink is LeaseExecs.SHRINK.
const Shrink = scanFn + `p=$1; cg=$2
for m in "$p"*/cancelled; do
  d=${m%/cancelled}
  [ -f "$m" ] && [ ! -f "$d/gone" ] && [ -f "$d/pid" ] || continue
  read -r lead _ < "$d/pid"
  known=' '; plain=' '
  [ -f "$d/procs" ] && read -r known < "$d/procs" && known=" $known "
  scan
  if [ "$known" = ' ' ]; then : > "$d/gone"; continue; fi
  set -- $known
  echo "left ${d#"$p"} $#"
done
for m in "$p"*/pid; do
  d=${m%/pid}
  [ -f "$m" ] && [ ! -f "$d/exit" ] && [ ! -f "$d/cancelled" ] || continue
  read -r lead _ < "$m"
  case $lead in ''|*[!0-9]*) continue ;; esac
  [ -d "/proc/$lead" ] || continue
  lim=
  [ -f "$d/limit" ] && read -r lim _ < "$d/limit"
  echo "runs ${d#"$p"} ${lim:--}"
done
if [ -r "$cg/memory.current" ] && [ -r "$cg/memory.stat" ]; then
  read -r cur < "$cg/memory.current"
  file=0; unwritten=0; slab=0
  while read -r k v; do
    case $k in
      active_file|inactive_file) file=$((file + v)) ;;
      file_dirty|file_writeback) unwritten=$((unwritten + v)) ;;
      slab_reclaimable) slab=$v ;;
    esac
  done < "$cg/memory.stat"
  [ "$unwritten" -le "$file" ] || unwritten=$file
  need=$((cur - (file - unwritten) - slab))
  [ "$need" -gt 0 ] || need=0
  echo "need $need"
  echo "unwritten $unwritten"
fi
echo done
`

// Leftovers is LeaseExecs.LEFTOVERS.
const Leftovers = markFn + napFn + `p=$1; term=$2; settle=$3; rp=') '
over() {
  if [ -f "$1/exit" ] || [ -f "$1/cancelled" ]; then return 0; fi
  [ -f "$1/pid" ] || return 1
  read -r lead _ < "$1/pid"
  case $lead in ''|*[!0-9]*) return 1 ;; esac
  [ ! -d "/proc/$lead" ]
}
left=' '; plain=' '
find_left() {
  old=$left; left=' '
  for c in "$p"*; do
    [ -d "$c" ] && [ ! -L "$c" ] || continue
    over "$c" || return 1
  done
  for f in /proc/[0-9]*/stat; do
    { read -r l < "$f"; } 2>/dev/null || continue
    q=${f#/proc/}; q=${q%/stat}
    [ "$q" != 1 ] && [ "$q" != "$$" ] || continue
    set -- ${l##*"$rp"}
    case $1 in Z|X) [ "${18:-0}" -gt 1 ] || continue ;; esac
    t=${20}
    case $plain in *" $q:$t "*) continue ;; esac
    case $old in
      *" $q:$t:"*) id=${old#*" $q:$t:"}; left="$left$q:$t:${id%% *} "; continue ;;
    esac
    plain="$plain$q:$t "
    mark "$q"
    case $mark in "$p"*) id=${mark#"$p"} ;; *) continue ;; esac
    case $id in ''|*[!A-Za-z0-9_-]*) continue ;; esac
    [ -d "$mark" ] && [ ! -L "$mark" ] && over "$mark" || continue
    left="$left$q:$t:$id "
    plain=${plain%"$q:$t "}
  done
}
send() {
  sig=$1
  for e in $left; do
    q=${e%%:*}; t=${e#*:}; t=${t%%:*}
    { read -r l < "/proc/$q/stat"; } 2>/dev/null || continue
    set -- ${l##*"$rp"}
    [ "${20}" != "$t" ] || kill -s "$sig" "$q" 2>/dev/null
  done
}
if ! find_left; then echo busy; echo done; exit 0; fi
for e in $left; do echo "ended ${e##*:}"; done
send TERM
clock; from=$up
while find_left && [ "$left" != ' ' ] && within "$term"; do nap; done
clock; from=$up
while [ "$left" != ' ' ] && within "$settle"; do
  send KILL; nap; find_left || break
done
set -- $left
[ "$#" = 0 ] || echo "stay $#"
echo done
`

// Write is LeaseExecs.WRITE.
const Write = napFn + `s=$1.sync; dir=$2; wait=$3; rp=') '
since() {
  t=
  { read -r l < "/proc/$1/stat"; } 2>/dev/null || return 0
  set -- ${l##*"$rp"}
  case $1 in Z|X) ;; *) t=${20} ;; esac
}
was=
[ -f "$s" ] && read -r was < "$s"
q=${was%%:*}
since "${q:-0}"
if [ -z "$t" ] || [ "$q:$t" != "$was" ]; then
  sync -f "$dir" </dev/null >/dev/null 2>&1 &
  q=$!
  since "$q"
  was=$q:$t
  echo "$was" > "$s"
fi
clock; from=$up
while [ -n "$t" ] && [ "$q:$t" = "$was" ] && within "$wait"; do nap; since "$q"; done
echo done
`

// Wait is LeaseExecs.WAIT.
const Wait = `p=$1; id=$2; d=$p$id
[ -d "$d" ] && [ ! -L "$d" ] || exit 0
i=0
while [ ! -f "$d/exit" ] && [ ! -f "$d/cancelled" ]; do
  if [ -f "$d/pid" ] && [ ! -L "$d/pid" ]; then
    read -r pid _ < "$d/pid"
    case "$pid" in
      ''|*[!0-9]*) break ;;
      *) [ -d "/proc/$pid" ] || break ;;
    esac
  fi
  if [ "$i" -lt 25 ]; then
    sleep 0.2 2>/dev/null || sleep 1
  else
    sleep 0.5 2>/dev/null || sleep 1
  fi
  i=$((i + 1))
done
[ -d "$d" ] && [ ! -L "$d" ] || exit 0
set -- $(ls -ldn "$d")
u=$3
rc=; o1=
[ -f "$d/exit" ] && [ ! -L "$d/exit" ] && read -r rc o1 _ < "$d/exit"
case "$rc" in *[!0-9]*) rc= ;; esac
if [ -n "$rc" ]; then
  o0=0
  [ -f "$d/oom0" ] && [ ! -L "$d/oom0" ] && read -r o0 _ < "$d/oom0"
  cut=
  [ -f "$d/cut" ] && [ ! -f "$d/cancelled" ] && cut=' cut'
  echo "$id $u EXITED $rc ${o0:-0} ${o1:-0}$cut"
elif [ -f "$d/cancelled" ]; then
  echo "$id $u CANCELLED"
else
  echo "$id $u FAILED"
fi
`
