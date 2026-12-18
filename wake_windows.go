//go:build windows

package gusset

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
	"unsafe"
)

var (
	modws2_32               = syscall.NewLazyDLL("ws2_32.dll")
	procWSADuplicateSocketW = modws2_32.NewProc("WSADuplicateSocketW")
	procWSASocketW          = modws2_32.NewProc("WSASocketW")
	procClosesocket         = modws2_32.NewProc("closesocket")
	procIoctlsocket         = modws2_32.NewProc("ioctlsocket")
	procWSAGetLastError     = modws2_32.NewProc("WSAGetLastError")
)

const (
	wsaInvalidSocket       = ^uintptr(0)
	wsaFromProtocolInfo    = ^uintptr(0) // -1 as int32
	wsaFlagNoHandleInherit = 0x80
	wsaFIONREAD            = 0x4004667F
)

// openWakeTransport creates a connected IPv4 loopback TCP socket pair
// (127.0.0.1:0) on Windows, verifies the peer address on Accept, enables
// TCP_NODELAY and SO_LINGER(0) to avoid Nagle delays and TIME_WAIT buildup,
// and duplicates the write-end Winsock SOCKET for Rust ownership.
func openWakeTransport() (wakeConn, uintptr, func(), error) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil, 0, nil, fmt.Errorf("gusset: listen loopback wake socket: %w", err)
	}
	defer func() { _ = ln.Close() }()

	// Bound the loopback handshake so an unexpected host firewall drop cannot
	// hang Handle.Open indefinitely.
	_ = ln.SetDeadline(time.Now().Add(5 * time.Second))

	type dialResult struct {
		conn *net.TCPConn
		err  error
	}
	dialCh := make(chan dialResult, 1)
	lnAddr := ln.Addr().(*net.TCPAddr)
	go func() {
		c, derr := net.DialTCP("tcp4", nil, lnAddr)
		dialCh <- dialResult{conn: c, err: derr}
	}()

	// Accept connections until we see the exact peer our dialer opened,
	// rejecting any unrelated local connection that races our ephemeral port.
	var (
		clientConn *net.TCPConn
		serverConn *net.TCPConn
		accepted   []*net.TCPConn
	)

	// Wait for the dialer first so we know its exact ephemeral LocalAddr.
	dr := <-dialCh
	if dr.err != nil {
		return nil, 0, nil, fmt.Errorf("gusset: dial loopback wake socket: %w", dr.err)
	}
	clientConn = dr.conn
	wantAddr := clientConn.LocalAddr().(*net.TCPAddr)

	for {
		c, aerr := ln.AcceptTCP()
		if aerr != nil {
			_ = clientConn.Close()
			for _, stray := range accepted {
				_ = stray.Close()
			}
			return nil, 0, nil, fmt.Errorf("gusset: accept loopback wake socket: %w", aerr)
		}
		peer, ok := c.RemoteAddr().(*net.TCPAddr)
		if ok && peer.IP.Equal(wantAddr.IP) && peer.Port == wantAddr.Port {
			serverConn = c
			break
		}
		// Reject unexpected local connection and keep waiting for our dialer.
		accepted = append(accepted, c)
	}
	for _, stray := range accepted {
		_ = stray.Close()
	}

	// Disable Nagle so 8-byte wake tokens flush immediately, and configure
	// SO_LINGER(0) so closing sends RST and avoids TIME_WAIT accumulation
	// across rapid handle open/close churn.
	if err := serverConn.SetNoDelay(true); err != nil {
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, 0, nil, fmt.Errorf("gusset: set TCP_NODELAY on wake reader: %w", err)
	}
	if err := clientConn.SetNoDelay(true); err != nil {
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, 0, nil, fmt.Errorf("gusset: set TCP_NODELAY on wake writer: %w", err)
	}
	if err := serverConn.SetLinger(0); err != nil {
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, 0, nil, fmt.Errorf("gusset: set SO_LINGER on wake reader: %w", err)
	}
	if err := clientConn.SetLinger(0); err != nil {
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, 0, nil, fmt.Errorf("gusset: set SO_LINGER on wake writer: %w", err)
	}

	// Duplicate the write-end SOCKET so Rust owns an independent OS socket
	// handle while Go closes clientConn immediately.
	writeSocket, err := duplicateWriteSocket(clientConn)
	_ = clientConn.Close()
	if err != nil {
		_ = serverConn.Close()
		return nil, 0, nil, err
	}

	cleanupWrite := func() {
		_, _, _ = procClosesocket.Call(writeSocket)
	}
	return serverConn, writeSocket, cleanupWrite, nil
}

func duplicateWriteSocket(conn *net.TCPConn) (uintptr, error) {
	rc, err := conn.SyscallConn()
	if err != nil {
		return wsaInvalidSocket, fmt.Errorf("gusset: wake socket SyscallConn: %w", err)
	}
	var (
		dupSock uintptr = wsaInvalidSocket
		dupErr  error
	)
	ctrlErr := rc.Control(func(fd uintptr) {
		// WSAPROTOCOL_INFOW is 628 bytes on both 32-bit and 64-bit Windows.
		var protoInfo [160]uint32
		r1, _, _ := procWSADuplicateSocketW.Call(
			fd,
			uintptr(uint32(os.Getpid())),
			uintptr(unsafe.Pointer(&protoInfo[0])),
		)
		if int32(r1) != 0 {
			wsaErr, _, _ := procWSAGetLastError.Call()
			dupErr = fmt.Errorf("gusset: WSADuplicateSocketW failed: WSA error %d", wsaErr)
			return
		}
		s, _, _ := procWSASocketW.Call(
			wsaFromProtocolInfo,
			wsaFromProtocolInfo,
			wsaFromProtocolInfo,
			uintptr(unsafe.Pointer(&protoInfo[0])),
			0,
			wsaFlagNoHandleInherit,
		)
		if s == wsaInvalidSocket {
			wsaErr, _, _ := procWSAGetLastError.Call()
			dupErr = fmt.Errorf("gusset: WSASocketW failed: WSA error %d", wsaErr)
			return
		}
		dupSock = s
	})
	if ctrlErr != nil {
		return wsaInvalidSocket, fmt.Errorf("gusset: wake socket Control: %w", ctrlErr)
	}
	if dupErr != nil {
		return wsaInvalidSocket, dupErr
	}
	return dupSock, nil
}

// unreadBytes queries FIONREAD on the Windows wake socket without blocking.
func (tr *ticketReader) unreadBytes() (uint32, bool) {
	if tr.rc == nil {
		return 0, false
	}
	var avail uint32
	var ok bool
	err := tr.rc.Control(func(fd uintptr) {
		r1, _, _ := procIoctlsocket.Call(fd, wsaFIONREAD, uintptr(unsafe.Pointer(&avail)))
		if int32(r1) == 0 {
			ok = true
		}
	})
	if err != nil {
		return 0, false
	}
	return avail, ok
}

// fillPlatform reads from the Windows loopback TCP wake socket.
//
// In readNow mode (draining owed wake tokens or overflow records without
// blocking), it checks FIONREAD first so the goroutine never blocks when no
// bytes are buffered. In readPark mode, it calls tr.f.Read(p) directly so the
// Go runtime parks the goroutine in IOCP without occupying an OS thread.
func (tr *ticketReader) fillPlatform(p []byte) (int, error) {
	switch tr.readMode {
	case readNow:
		if avail, ok := tr.unreadBytes(); ok && avail == 0 {
			return 0, nil
		}
		return tr.f.Read(p)
	case readPark:
		return tr.f.Read(p)
	default: // readSpin (pipe-only mode without ring)
		if !tr.lastTicket.IsZero() {
			budget := tr.spinBudget()
			for i := 0; ; i++ {
				if avail, ok := tr.unreadBytes(); !ok || avail > 0 {
					break
				}
				if i&7 == 7 && time.Since(tr.lastTicket) >= budget {
					break
				}
				tr.pollPause()
			}
		}
		return tr.f.Read(p)
	}
}

// readOnce is unused on Windows (fillPlatform uses FIONREAD + net.TCPConn.Read
// backed by Go's IOCP netpoller) but kept so ticketReader shares one layout.
func (tr *ticketReader) readOnce(_ uintptr) bool { return true }
