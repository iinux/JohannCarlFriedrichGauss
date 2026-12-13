# 本目录下有多个 main 包（eml.go、eml-viewer.go），只能按文件名构建 smtp-relay-server
ifeq ($(shell go env GOOS),linux)
BIRTHTIME = smtp-birthtime_linux.go
else
BIRTHTIME = smtp-birthtime_other.go
endif

all:
	go build -ldflags="-s -w" -o smtp-relay-server smtp-relay-server.go smtp-http-server.go $(BIRTHTIME)

clean:
	rm -f smtp-relay-server

.PHONY: all clean
