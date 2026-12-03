//go:build darwin

package tui

import (
	"syscall"
)

func selectRead2(fd1, fd2 int) (ready1, ready2 bool, err error) {
	if fd1 < 0 || fd2 < 0 || fd1 >= 1024 || fd2 >= 1024 {
		return true, false, nil
	}
	for {
		var rset syscall.FdSet
		rset.Bits[fd1/32] |= 1 << (uint(fd1) % 32)
		rset.Bits[fd2/32] |= 1 << (uint(fd2) % 32)
		nfds := fd1
		if fd2 > nfds {
			nfds = fd2
		}
		err = syscall.Select(nfds+1, &rset, nil, nil, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return false, false, err
		}
		ready1 = rset.Bits[fd1/32]&(1<<(uint(fd1)%32)) != 0
		ready2 = rset.Bits[fd2/32]&(1<<(uint(fd2)%32)) != 0
		return ready1, ready2, nil
	}
}
