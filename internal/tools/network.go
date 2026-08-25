package tools

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"

	"telegram-pc-ai/internal/protocol"
)

// Connection is one socket reported by get_network_connections.
type Connection struct {
	Protocol    string `json:"protocol"`
	LocalAddr   string `json:"local_address"`
	LocalPort   int    `json:"local_port"`
	RemoteAddr  string `json:"remote_address,omitempty"`
	RemotePort  int    `json:"remote_port,omitempty"`
	State       string `json:"state"`
	PID         int    `json:"pid,omitempty"`
	ProcessName string `json:"process_name,omitempty"`
}

// ConnectionsResult is the payload of get_network_connections.
type ConnectionsResult struct {
	Connections []Connection `json:"connections"`
	Total       int          `json:"total"`
	Note        string       `json:"note,omitempty"`
}

// tcpStates maps the hex state column of /proc/net/tcp to readable names.
var tcpStates = map[string]string{
	"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1",
	"05": "FIN_WAIT2", "06": "TIME_WAIT", "07": "CLOSE", "08": "CLOSE_WAIT",
	"09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING",
}

// networkConnections answers "what is using port 3000?".
//
// It reads /proc/net directly rather than shelling out to ss or lsof, so it
// works on a minimal system and needs no entry in the command allow-list.
func (e *Executor) networkConnections(ctx context.Context, args json.RawMessage) (any, *protocol.Binary, *protocol.Error) {
	var a struct {
		Port int `json:"port"`
	}
	if err := decode(args, &a); err != nil {
		return nil, nil, err
	}
	if a.Port < 0 || a.Port > 65535 {
		return nil, nil, protocol.Errorf(protocol.ErrInvalidArgument, "port must be between 0 and 65535")
	}

	sources := []struct {
		file  string
		proto string
	}{
		{"/proc/net/tcp", "tcp"},
		{"/proc/net/tcp6", "tcp6"},
		{"/proc/net/udp", "udp"},
		{"/proc/net/udp6", "udp6"},
	}

	var conns []Connection
	inodes := map[uint64]int{} // socket inode -> index into conns
	for _, src := range sources {
		parsed, err := parseProcNet(src.file, src.proto)
		if err != nil {
			continue // a missing tcp6 file on an IPv4-only host is not an error
		}
		for _, entry := range parsed {
			if a.Port != 0 && entry.conn.LocalPort != a.Port && entry.conn.RemotePort != a.Port {
				continue
			}
			conns = append(conns, entry.conn)
			inodes[entry.inode] = len(conns) - 1
		}
	}

	note := ""
	if len(inodes) > 0 {
		if matched := attachProcesses(conns, inodes); !matched {
			note = "Process names are only available for sockets owned by the user running the agent."
		}
	}
	sort.SliceStable(conns, func(i, j int) bool { return conns[i].LocalPort < conns[j].LocalPort })
	if conns == nil {
		conns = []Connection{}
	}
	return &ConnectionsResult{Connections: conns, Total: len(conns), Note: note}, nil, nil
}

type netEntry struct {
	conn  Connection
	inode uint64
}

func parseProcNet(path, proto string) ([]netEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []netEntry
	scanner := bufio.NewScanner(f)
	scanner.Scan() // header
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 {
			continue
		}
		localIP, localPort, err := parseHexAddr(fields[1])
		if err != nil {
			continue
		}
		remoteIP, remotePort, err := parseHexAddr(fields[2])
		if err != nil {
			continue
		}
		state := tcpStates[strings.ToUpper(fields[3])]
		if strings.HasPrefix(proto, "udp") {
			state = "UDP"
		}
		inode, _ := strconv.ParseUint(fields[9], 10, 64)

		conn := Connection{
			Protocol: proto, LocalAddr: localIP, LocalPort: localPort, State: state,
		}
		if remotePort != 0 {
			conn.RemoteAddr = remoteIP
			conn.RemotePort = remotePort
		}
		out = append(out, netEntry{conn: conn, inode: inode})
	}
	return out, scanner.Err()
}

// parseHexAddr decodes the "0100007F:1F90" address format used by /proc/net.
// The IPv4 bytes are little-endian; IPv6 is four little-endian 32-bit words.
func parseHexAddr(s string) (string, int, error) {
	host, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return "", 0, fmt.Errorf("malformed address %q", s)
	}
	port, err := strconv.ParseUint(portHex, 16, 32)
	if err != nil {
		return "", 0, err
	}
	raw, err := hex.DecodeString(host)
	if err != nil {
		return "", 0, err
	}
	switch len(raw) {
	case 4:
		return net.IPv4(raw[3], raw[2], raw[1], raw[0]).String(), int(port), nil
	case 16:
		ip := make(net.IP, 16)
		for i := 0; i < 16; i += 4 {
			word := binary.LittleEndian.Uint32(raw[i : i+4])
			binary.BigEndian.PutUint32(ip[i:i+4], word)
		}
		return ip.String(), int(port), nil
	default:
		return "", 0, fmt.Errorf("unexpected address length %d", len(raw))
	}
}

// attachProcesses walks /proc/*/fd looking for the socket inodes collected
// above. It reports whether at least one socket could be attributed.
func attachProcesses(conns []Connection, inodes map[uint64]int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	matched := false
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		fdDir := filepath.Join("/proc", entry.Name(), "fd")
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue // another user's process; not an error
		}
		var name string
		for _, fd := range fds {
			info, err := os.Stat(filepath.Join(fdDir, fd.Name()))
			if err != nil {
				continue
			}
			sys, ok := info.Sys().(*syscall.Stat_t)
			if !ok || info.Mode()&os.ModeSocket == 0 {
				continue
			}
			idx, tracked := inodes[sys.Ino]
			if !tracked {
				continue
			}
			if name == "" {
				if st, err := readProcess(pid); err == nil {
					name = st.name
				}
			}
			conns[idx].PID = pid
			conns[idx].ProcessName = name
			matched = true
		}
	}
	return matched
}
