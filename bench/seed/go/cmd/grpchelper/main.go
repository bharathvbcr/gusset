package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"ffibench"

	"google.golang.org/grpc"
)

type spinService struct{}

func (spinService) Spin(_ context.Context, iters *uint64) (*uint64, error) {
	res := ffibench.Spin(*iters)
	return &res, nil
}

func main() {
	sock := flag.String("sock", "", "Unix domain socket path to listen on")
	flag.Parse()
	if *sock == "" {
		fmt.Fprintln(os.Stderr, "grpchelper: -sock is required")
		os.Exit(2)
	}

	_ = os.Remove(*sock)
	lis, err := net.Listen("unix", *sock)
	if err != nil {
		fmt.Fprintf(os.Stderr, "grpchelper: listen %s: %v\n", *sock, err)
		os.Exit(1)
	}
	defer os.Remove(*sock)

	srv := grpc.NewServer(grpc.MaxConcurrentStreams(4096))
	srv.RegisterService(&ffibench.SpinServiceDesc, spinService{})

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		srv.Stop()
	}()

	if err := srv.Serve(lis); err != nil {
		fmt.Fprintf(os.Stderr, "grpchelper: serve: %v\n", err)
		os.Exit(1)
	}
}
