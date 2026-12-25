package adapters

import (
	"crypto/rand"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

const programScanDarwin = `/usr/bin/perl -e '
my $key = do { open my $file, "<", "key-pattern"; <$file> }; chomp $key;
my ($scanned, $leaks, %seen) = (0, 0); my @waiting = (SCAN_ROOT, $$);
while (defined(my $pid = shift @waiting)) {
  next if $seen{$pid}++;
  my $list = "\0" x 65536; my $bytes = syscall(336, 1, 6, $pid, 0, $list, length $list);
  push @waiting, grep { $_ > 0 } unpack("i*", substr($list, 0, $bytes > 0 ? $bytes : 0));
  my $buffer = "\0" x 262144; my $size = pack("Q", length $buffer);
  next if syscall(202, pack("i3", 1, 49, $pid), 3, $buffer, $size, 0, 0) != 0;
  $scanned++; $leaks++ if index(substr($buffer, 0, unpack("Q", $size)), $key) >= 0;
}
print "scanned=$scanned leaks=$leaks\n";'
`

const programScanLinux = `scanned=0; leaks=0
programs() {
  if [ "$(readlink /proc/self/ns/pid)" != 'SCAN_NAMESPACE' ]; then ls /proc | grep -E '^[0-9]+$'; return; fi
  waiting=SCAN_ROOT
  while [ -n "$waiting" ]; do
    echo $waiting; next=
    for program in $waiting; do next="$next $(grep -l -E "^PPid:[[:space:]]+$program\$" /proc/[0-9]*/status 2>/dev/null | cut -d/ -f3)"; done
    waiting=$(echo $next)
  done
}
for program in $(programs); do
  scanned=$((scanned + 1))
  if cat "/proc/$program/environ" "/proc/$program/cmdline" 2>/dev/null | tr '\000' '\n' | grep -q -F -f key-pattern; then leaks=$((leaks + 1)); fi
done
echo "scanned=$scanned leaks=$leaks"
`

var programScanReport = regexp.MustCompile(`scanned=(\d+) leaks=(\d+)`)

func syntheticSecret(name string) string { return "synthetic-" + name + "-" + rand.Text() }

func programScan() string {
	script, namespace := programScanDarwin, ""
	if runtime.GOOS == "linux" {
		script = programScanLinux
		namespace, _ = os.Readlink("/proc/self/ns/pid")
	}
	return strings.NewReplacer("SCAN_ROOT", strconv.Itoa(os.Getpid()), "SCAN_NAMESPACE", namespace).Replace(script)
}
