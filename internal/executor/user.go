package executor

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// resolveUser turns an image's USER ("", "uid", "name", "uid:gid",
// "name:group") into numeric IDs, reading /etc/passwd and /etc/group of the
// rootfs through an os.Root so a symlinked file cannot point at the host's.
// Like Docker, a user without a group gets its passwd primary group, or 0.
func resolveUser(rootfs, spec string) (uid, gid uint32, err error) {
	if spec == "" {
		return 0, 0, nil
	}
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	read := func(name string) []byte {
		b, _ := root.ReadFile(name) // a missing file just means no names
		return b
	}
	userPart, groupPart, hasGroup := strings.Cut(spec, ":")
	var primary uint32
	if n, ok := numeric(userPart); ok {
		uid = n
		if f, ok := lookup(read("etc/passwd"), func(f []string) bool { return f[2] == userPart }, 4); ok {
			primary, _ = numeric(f[3])
		}
	} else {
		f, ok := lookup(read("etc/passwd"), func(f []string) bool { return f[0] == userPart }, 4)
		if !ok {
			return 0, 0, fmt.Errorf("image user %q is not in the image's /etc/passwd", userPart)
		}
		var ok1, ok2 bool
		uid, ok1 = numeric(f[2])
		primary, ok2 = numeric(f[3])
		if !ok1 || !ok2 {
			return 0, 0, fmt.Errorf("image /etc/passwd entry for %q is malformed", userPart)
		}
	}
	if !hasGroup {
		return uid, primary, nil
	}
	if n, ok := numeric(groupPart); ok {
		return uid, n, nil
	}
	f, ok := lookup(read("etc/group"), func(f []string) bool { return f[0] == groupPart }, 3)
	if !ok {
		return 0, 0, fmt.Errorf("image group %q is not in the image's /etc/group", groupPart)
	}
	if gid, ok = numeric(f[2]); !ok {
		return 0, 0, fmt.Errorf("image /etc/group entry for %q is malformed", groupPart)
	}
	return uid, gid, nil
}

func numeric(s string) (uint32, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	return uint32(n), err == nil
}

// lookup returns the first colon-separated line with at least min fields
// that match accepts.
func lookup(data []byte, match func([]string) bool, min int) ([]string, bool) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, ":")
		if len(f) >= min && match(f) {
			return f, true
		}
	}
	return nil, false
}
