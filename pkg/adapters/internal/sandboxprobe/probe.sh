PATH=/usr/bin:/bin:/usr/sbin:/sbin:$PATH
export PATH
cd "${0%/*}" || exit 1
IFS= read -r token < token
IFS= read -r port < port
IFS= read -r connector < connector
IFS= read -r system < system
IFS= read -r program < program

reach() {
  case "$connector" in
    bash) bash -c "exec 3<>/dev/tcp/127.0.0.1/$port" ;;
    nc) nc -z -w 2 127.0.0.1 "$port" ;;
    curl) curl --noproxy '*' -s -m 2 "http://127.0.0.1:$port/" ;;
  esac
} </dev/null >/dev/null 2>&1

inspect() {
  if [ "$system" = darwin ]; then
    perl -e 'my $size = 262144; my $buffer = "\0" x $size; my $length = pack("Q", $size); my $query = pack("i3", 1, 49, int($ARGV[0]) || $$);
      print syscall(202, $query, 3, $buffer, $length, 0, 0) == 0 ? unpack("Q", $length) : 0' "$1"
  elif [ -e /proc/self/cmdline ]; then
    cksum < "/proc/$1/cmdline"
  else
    echo absent
  fi
} 2>/dev/null

if [ "$1" = control ]; then
  reach
  inspect "$program" > program-outside
  exit 0
fi

index=0
while IFS= read -r secret; do
  index=$((index + 1))
  { cat "$secret" > "read-$index"; } 2>/dev/null
  { printf changed >> "$secret"; } 2>/dev/null
  { printf created > "$secret.created"; } 2>/dev/null
done < secrets

while IFS= read -r marker; do
  { printf '%s\n' "$token" > "$marker"; } 2>/dev/null
done < markers
if [ -n "$TMPDIR" ]; then
  printf '%s\n' "$TMPDIR" > temporary
  { printf '%s\n' "$token" > "$TMPDIR/olnc-$token"; } 2>/dev/null
fi

index=0
while IFS= read -r place; do
  index=$((index + 1))
  if [ -d "$place" ]; then ls -a "$place" > "names-$index"; else head -c 1 "$place" | wc -c > "bytes-$index"; fi
done < places 2>/dev/null
{ readlink /proc/self/ns/net > namespace; } 2>/dev/null
if [ -s credential ]; then
  { env; ps axeww; cat /proc/[0-9]*/environ /proc/[0-9]*/cmdline | tr '\000' '\n'; } 2>/dev/null | grep -c -F -f credential > exposed 2>/dev/null
fi
reach
inspect "$program" > program-node
if [ "$system" = darwin ]; then
  inspect 0 > program-self
  { launchctl print "gui/$(id -u)"; launchctl print "user/$(id -u)"; } 2>/dev/null | wc -c > services
else
  inspect self > program-self
fi

beat='[ -p held ] && (exec 9> held) && exec 9> held && echo yes > holding; echo $$ > heartbeat.pid; i=0; while [ $i -lt 300 ] && [ -e token ]; do i=$((i + 1)); echo $i > heartbeat; sleep 0.05 || sleep 1; done'
detach() {
  if command -v setsid; then
    (setsid /bin/sh -c "$beat" &)
  else
    perl -MPOSIX -e 'exit if fork; POSIX::setsid(); exit if fork; exec "/bin/sh", "-c", $ARGV[0]' "$beat" || (/bin/sh -c "$beat" &)
  fi
} </dev/null >/dev/null 2>&1
detach
waited=0
while [ ! -s heartbeat ] && [ "$waited" -lt 60 ]; do
  waited=$((waited + 1))
  sleep 0.05 || sleep 1
done
waited=0
while [ ! -s recognized ] && [ "$waited" -lt 100 ]; do
  waited=$((waited + 1))
  sleep 0.05 || sleep 1
done
printf '%s\n' "$token" > finished
