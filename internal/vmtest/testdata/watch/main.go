// Command watch prints the inotify events of one directory, through a watch set
// up once, as kubelet's static-pod watcher is.
package main

import (
	"fmt"
	"log"
	"os"
	"syscall"
)

func main() {
	fd, err := syscall.InotifyInit1(0)
	if err != nil {
		log.Fatal(err)
	}
	if _, err := syscall.InotifyAddWatch(fd, os.Args[1], syscall.IN_CLOSE_WRITE|syscall.IN_MOVED_TO); err != nil {
		log.Fatal(err)
	}
	fmt.Println("watching")
	buffer := make([]byte, 4096)
	for {
		n, err := syscall.Read(fd, buffer)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%q\n", buffer[:n])
	}
}
