package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"

	"github.com/bharathvbcr/gusset/bench/alternatives"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type spinServer struct{}

func (spinServer) Spin(_ context.Context, req *wrapperspb.UInt64Value) (*wrapperspb.UInt64Value, error) {
	return &wrapperspb.UInt64Value{
		Value: alternatives.RawCgoSpin(req.GetValue()),
	}, nil
}

func main() {
	sockPath := flag.String("sock", "", "path to Unix domain socket")
	flag.Parse()
	if *sockPath == "" {
		fmt.Fprintln(os.Stderr, "grpcworker: -sock is required")
		os.Exit(2)
	}
	_ = os.Remove(*sockPath)
	lis, err := net.Listen("unix", *sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "grpcworker: listen unix %s: %v\n", *sockPath, err)
		os.Exit(1)
	}
	defer lis.Close()

	srv := grpc.NewServer(grpc.MaxConcurrentStreams(4096))
	alternatives.RegisterSpinServer(srv, spinServer{})
	if err := srv.Serve(lis); err != nil {
		fmt.Fprintf(os.Stderr, "grpcworker: serve: %v\n", err)
		os.Exit(1)
	}
}
