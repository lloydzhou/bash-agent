CC      = gcc
CFLAGS  = -std=c11 -Wall -Wextra -Wno-unused-parameter -O2 -g -D_GNU_SOURCE -Ivendor/linenoise
LDFLAGS = -lcurl -lpthread

BUILDDIR = build
SRCS = cagent.c agent.c store.c transport.c tools.c display.c \
       msgqueue.c readline.c json.c util.c protocol.c acp.c
VENDOR_SRCS = vendor/linenoise/linenoise.c
OBJS = $(patsubst %.c,$(BUILDDIR)/%.o,$(SRCS)) $(patsubst %.c,$(BUILDDIR)/%.o,$(VENDOR_SRCS))
TARGET = ../dist/cagent

.PHONY: all clean test-continue test-transport

all: $(TARGET)

$(TARGET): $(OBJS)
	@mkdir -p ../dist
	$(CC) $(CFLAGS) -o $@ $^ $(LDFLAGS)

$(BUILDDIR)/%.o: %.c
	@mkdir -p $(dir $@)
	$(CC) $(CFLAGS) -c -o $@ $<

clean:
	rm -rf $(BUILDDIR) $(TARGET) test_classify test_continue test_transport

test-classify: test_classify.c
	$(MAKE) $(BUILDDIR)/tools_test.o CFLAGS="$(CFLAGS) -DTEST_CLASSIFY" OBJS="$(filter-out $(BUILDDIR)/cagent.o $(BUILDDIR)/tools.o,$(OBJS)) $(BUILDDIR)/tools_test.o"
	$(CC) $(CFLAGS) -DTEST_CLASSIFY -o test_classify test_classify.c $(filter-out $(BUILDDIR)/cagent.o $(BUILDDIR)/tools.o,$(OBJS)) $(BUILDDIR)/tools_test.o $(LDFLAGS)
	@./test_classify

test-continue: test_continue.c store.c util.c json.c
	$(CC) $(CFLAGS) -o test_continue test_continue.c store.c util.c json.c
	@./test_continue

test-transport: test_transport.c transport.c util.c json.c
	$(CC) $(CFLAGS) -o test_transport test_transport.c util.c json.c $(LDFLAGS)
	@./test_transport

$(BUILDDIR)/tools_test.o: tools.c tools.h agent.h msgqueue.h protocol.h json.h util.h
	$(CC) $(CFLAGS) -DTEST_CLASSIFY -c -o $@ tools.c

# 依赖关系
$(BUILDDIR)/acp.o: acp.c acp.h store.h json.h util.h
$(BUILDDIR)/cagent.o: cagent.c acp.h agent.h store.h transport.h tools.h display.h msgqueue.h readline.h protocol.h util.h
$(BUILDDIR)/agent.o: agent.c agent.h prompt_gen.h store.h transport.h tools.h msgqueue.h protocol.h json.h util.h
$(BUILDDIR)/store.o: store.c store.h json.h util.h
$(BUILDDIR)/transport.o: transport.c transport.h json.h util.h
$(BUILDDIR)/tools.o: tools.c tools.h agent.h msgqueue.h protocol.h json.h util.h
$(BUILDDIR)/display.o: display.c display.h protocol.h util.h
$(BUILDDIR)/msgqueue.o: msgqueue.c msgqueue.h
$(BUILDDIR)/readline.o: readline.c readline.h msgqueue.h protocol.h util.h vendor/linenoise/linenoise.h
$(BUILDDIR)/json.o: json.c json.h
$(BUILDDIR)/util.o: util.c util.h
$(BUILDDIR)/protocol.o: protocol.c protocol.h util.h

# vendor (submodule)
$(BUILDDIR)/vendor/linenoise/linenoise.o: vendor/linenoise/linenoise.c vendor/linenoise/linenoise.h
