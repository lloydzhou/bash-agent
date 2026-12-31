#include "acp.h"
#include "store.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <poll.h>
#include <pthread.h>
#include <signal.h>
#include <spawn.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#ifdef __APPLE__
#include <libproc.h>
#else
#include <dirent.h>
#endif

extern char **environ;

typedef struct Session {
    char *id, *cwd;
    SessionPaths paths;
    pthread_t thread;
    int running;
    atomic_int cancelled;
    atomic_int done;
    struct Session *next;
} Session;

typedef struct {
    const char *name, *home;
    char **argv;
    size_t arg_count;
    StrBuf models;
    int auth_missing;
    Session *sessions;
} Server;

typedef struct ToolCall {
    char *id, *name;
    struct ToolCall *next;
} ToolCall;

typedef struct {
    Session *session;
    char *id;
    pid_t pid;
    int output, lock;
    ToolCall *tools;
    long long input, output_tokens, cached_read, cached_write;
    char *error;
    const char *stop;
} Turn;

static volatile sig_atomic_t shutdown_requested;
static atomic_int output_failed;

static void shutdown_handler(int sig) {
    (void)sig;
    shutdown_requested = 1;
}

static int open_pipe(int fds[2]) {
    if (pipe(fds) != 0) return -1;
    if (fcntl(fds[0], F_SETFD, FD_CLOEXEC) != -1 &&
        fcntl(fds[1], F_SETFD, FD_CLOEXEC) != -1) return 0;
    close(fds[0]);
    close(fds[1]);
    return -1;
}

/* Event producers never write to the client pipe. The dispatcher drains
 * this bounded queue while still servicing incoming cancellation requests. */
typedef struct OutputFrame {
    StrBuf data;
    size_t offset;
    struct OutputFrame *next;
} OutputFrame;

static pthread_mutex_t output_mutex = PTHREAD_MUTEX_INITIALIZER;
static OutputFrame *output_head, *output_tail;
static size_t output_bytes;
static const size_t output_limit = 16 * 1024 * 1024;

static void send_frame(StrBuf *frame) {
    sb_append_char(frame, '\n');
    pthread_mutex_lock(&output_mutex);
    if (!atomic_load(&output_failed)) {
        OutputFrame *entry = frame->len <= output_limit - output_bytes ? calloc(1, sizeof(*entry)) : NULL;
        if (entry) {
            entry->data = *frame;
            sb_init(frame);
            if (output_tail) output_tail->next = entry;
            else output_head = entry;
            output_tail = entry;
            output_bytes += entry->data.len;
        } else {
            atomic_store(&output_failed, 1);
        }
    }
    pthread_mutex_unlock(&output_mutex);
}

static int has_output(void) {
    pthread_mutex_lock(&output_mutex);
    int pending = output_head != NULL;
    pthread_mutex_unlock(&output_mutex);
    return pending;
}

static void release_frame(void) {
    OutputFrame *entry = output_head;
    output_head = entry->next;
    if (!output_head) output_tail = NULL;
    output_bytes -= entry->data.len;
    sb_free(&entry->data);
    free(entry);
}

static void flush_output(void) {
    pthread_mutex_lock(&output_mutex);
    OutputFrame *entry = output_head;
    if (entry) {
        ssize_t len = write(STDOUT_FILENO, entry->data.data + entry->offset, entry->data.len - entry->offset);
        if (len > 0) {
            entry->offset += (size_t)len;
            if (entry->offset == entry->data.len) release_frame();
        } else if (len < 0 && errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR) {
            atomic_store(&output_failed, 1);
        }
    }
    pthread_mutex_unlock(&output_mutex);
}

static void reply(const char *id, const char *result) {
    StrBuf frame;
    sb_init(&frame);
    sb_appendf(&frame, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}", id, result);
    send_frame(&frame);
    sb_free(&frame);
}

static void reply_error(const char *id, int code, const char *message, const char *detail) {
    StrBuf frame;
    sb_init(&frame);
    sb_appendf(&frame, "{\"jsonrpc\":\"2.0\",\"id\":%s,\"error\":{\"code\":%d,\"message\":", id, code);
    sb_append_json_string(&frame, message);
    if (detail) {
        sb_append(&frame, ",\"data\":{\"message\":");
        sb_append_json_string(&frame, detail);
        sb_append_char(&frame, '}');
    }
    sb_append(&frame, "}}");
    send_frame(&frame);
    sb_free(&frame);
}

static void begin_update(StrBuf *frame, const char *sid, const char *update) {
    sb_init(frame);
    sb_append(frame, "{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{\"sessionId\":");
    sb_append_json_string(frame, sid);
    sb_appendf(frame, ",\"update\":{\"sessionUpdate\":\"%s\"", update);
}

static void send_update(StrBuf *frame) {
    sb_append(frame, "}}}");
    send_frame(frame);
    sb_free(frame);
}

static void append_raw(StrBuf *out, JsonVal value) {
    if (value.src) sb_append_json_line(out, value.src + value.start, value.end - value.start);
    else sb_append(out, "null");
}

static void append_text(StrBuf *out, const char *text) {
    sb_append(out, "{\"type\":\"text\",\"text\":");
    sb_append_json_string(out, text ? text : "");
    sb_append_char(out, '}');
}

static void append_tool_id(StrBuf *out, const ToolCall *tool) {
    sb_append(out, ",\"toolCallId\":");
    sb_append_json_string(out, tool->id);
    sb_append(out, ",\"_meta\":{\"bash-agent\":{\"name\":");
    sb_append_json_string(out, tool->name);
    sb_append(out, "}}");
}

static const char *tool_kind(const char *name) {
    if (!strcmp(name, "Bash")) return "execute";
    if (!strcmp(name, "Read")) return "read";
    if (!strcmp(name, "Write") || !strcmp(name, "Edit")) return "edit";
    if (!strcmp(name, "Grep") || !strcmp(name, "Glob")) return "search";
    if (!strcmp(name, "SubAgent")) return "think";
    return "other";
}

static void start_tool(Turn *turn, char *id, char *name, JsonVal input) {
    if (!id || !*id || !name) {
        free(id);
        free(name);
        return;
    }
    ToolCall *tool = malloc(sizeof(*tool));
    if (!tool) {
        free(id);
        free(name);
        return;
    }
    *tool = (ToolCall){.id = id, .name = name, .next = turn->tools};
    turn->tools = tool;

    char *args = json_string_val(input);
    if (args) input = json_parse_root(args).val;
    char *command = !strcmp(name, "Bash") ? json_get_string(input, "command") : NULL;
    char *path = json_get_string(input, "file_path");
    if (!path && !strcmp(tool_kind(name), "search")) path = json_get_string(input, "path");

    StrBuf frame;
    begin_update(&frame, turn->session->id, "tool_call");
    append_tool_id(&frame, tool);
    sb_appendf(&frame, ",\"status\":\"in_progress\",\"kind\":\"%s\",\"title\":", tool_kind(name));
    if (command) util_truncate_chars(command, 80);
    sb_append_json_string(&frame, command && *command ? command : name);
    sb_append(&frame, ",\"rawInput\":");
    if (input.type == JSON_OBJECT) append_raw(&frame, input);
    else sb_append(&frame, "{}");
    if (path && *path) {
        sb_append(&frame, ",\"locations\":[{\"path\":");
        sb_append_json_string(&frame, path);
        long long line = json_get_ll(input, "offset");
        if (line > 0 && !strcmp(name, "Read")) sb_appendf(&frame, ",\"line\":%lld", line);
        sb_append(&frame, "}]");
    }
    send_update(&frame);
    free(path);
    free(command);
    free(args);
}

static void finish_tool(Turn *turn, ToolCall **slot, const char *content, int failed) {
    ToolCall *tool = *slot;
    StrBuf frame;
    begin_update(&frame, turn->session->id, "tool_call_update");
    append_tool_id(&frame, tool);
    sb_appendf(&frame, ",\"status\":\"%s\",\"content\":[{\"type\":\"content\",\"content\":",
               failed ? "failed" : "completed");
    append_text(&frame, content);
    sb_append(&frame, "}]");
    send_update(&frame);
    *slot = tool->next;
    free(tool->id);
    free(tool->name);
    free(tool);
}

static void finish_tool_by_id(Turn *turn, const char *id, const char *content, int failed) {
    for (ToolCall **tool = &turn->tools; id && *tool; tool = &(*tool)->next) {
        if (!strcmp((*tool)->id, id)) {
            finish_tool(turn, tool, content, failed);
            return;
        }
    }
}

static void emit_sub_agent(Turn *turn, JsonVal event, int starting) {
    char *sid = json_get_string(event, "session_id");
    if (!sid || !*sid) {
        free(sid);
        return;
    }
    StrBuf id;
    sb_init(&id);
    sb_appendf(&id, "sub:%s", sid);
    if (starting) {
        start_tool(turn, strdup(id.data), strdup("SubAgent"), event);
    } else {
        char *text = json_get_string(event, "text");
        char *status = json_get_string(event, "status");
        finish_tool_by_id(turn, id.data, text, !status || strcmp(status, "ok"));
        free(text);
        free(status);
    }
    sb_free(&id);
    free(sid);
}

static void emit_usage(Turn *turn, JsonVal event) {
    turn->input += json_get_ll(event, "input_tokens");
    turn->output_tokens += json_get_ll(event, "output_tokens");
    turn->cached_read += json_get_ll(event, "cache_read_input_tokens");
    turn->cached_write += json_get_ll(event, "cache_creation_input_tokens");
    StrBuf frame;
    sb_init(&frame);
    sb_append(&frame, "{\"jsonrpc\":\"2.0\",\"method\":\"_bash-agent/usage\",\"params\":");
    append_raw(&frame, event);
    sb_append_char(&frame, '}');
    send_frame(&frame);
}

static void emit_event(Turn *turn, const char *line) {
    JsonParse doc = json_parse_root(line);
    if (doc.error || doc.val.type != JSON_OBJECT) return;
    JsonVal event = doc.val;
    char *type = json_get_string(event, "type");
    if (!type) return;

    if (!strcmp(type, "text") || !strcmp(type, "thinking")) {
        char *text = json_get_string(event, "content");
        StrBuf frame;
        begin_update(&frame, turn->session->id, !strcmp(type, "text") ? "agent_message_chunk" : "agent_thought_chunk");
        sb_append(&frame, ",\"content\":");
        append_text(&frame, text);
        send_update(&frame);
        free(text);
    } else if (!strcmp(type, "usage")) {
        emit_usage(turn, event);
    } else if (!strcmp(type, "tool_call")) {
        start_tool(turn, json_get_string(event, "id"), json_get_string(event, "name"), json_get(event, "input"));
    } else if (!strcmp(type, "tool_result")) {
        char *id = json_get_string(event, "tool_use_id");
        char *content = json_get_string(event, "content");
        int failed = json_get_bool(event, "is_error", false) || json_get_int(event, "exit_code") != 0 ||
                     (content && !strncmp(content, "Error:", 6));
        finish_tool_by_id(turn, id, content, failed);
        free(content);
        free(id);
    } else if (!strcmp(type, "sub_agent_start") || !strcmp(type, "sub_agent_result")) {
        emit_sub_agent(turn, event, !strcmp(type, "sub_agent_start"));
    } else if (!strcmp(type, "stop")) {
        char *reason = json_get_string(event, "reason");
        if (reason) {
            if (!strcmp(reason, "max_tokens") || !strcmp(reason, "length")) turn->stop = "max_tokens";
            else if (!strcmp(reason, "interrupted")) turn->stop = "cancelled";
            else if (!strcmp(reason, "error") && !turn->error) turn->error = strdup("Agent turn failed");
            free(reason);
        }
    } else if (!strcmp(type, "error")) {
        free(turn->error);
        turn->error = json_get_string(event, "message");
    }
    free(type);
}

/* Both pipes use the same framing. Keep partial lines across reads and never
 * block on a half-written line while a client can cancel or close stdin. */
static ssize_t read_lines(int fd, StrBuf *pending, void (*handle)(void *, const char *), void *ctx) {
    char chunk[8192];
    ssize_t len = read(fd, chunk, sizeof(chunk));
    if (len <= 0) return len;
    const char *start = chunk;
    const char *end = chunk + len;
    const char *newline;
    while ((newline = memchr(start, '\n', (size_t)(end - start)))) {
        sb_appendn(pending, start, (size_t)(newline - start));
        if (pending->len) handle(ctx, pending->data);
        sb_truncate(pending, 0);
        start = newline + 1;
    }
    sb_appendn(pending, start, (size_t)(end - start));
    return len;
}

static void handle_event(void *ctx, const char *line) {
    emit_event(ctx, line);
}

static long long now_ms(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return ts.tv_sec * 1000LL + ts.tv_nsec / 1000000;
}

/* Every turn has its own OS session. Native tools keep their own process
 * groups for timeouts, so signal any such groups in the turn's session. */
static void signal_tool_group(pid_t leader, pid_t pid, int sig) {
    if (pid <= 0 || pid == leader || getsid(pid) != leader) return;
    pid_t group = getpgid(pid);
    if (group > 0 && group != leader) kill(-group, sig);
}

static void signal_turn_tools(pid_t leader, int sig) {
#ifdef __APPLE__
    int bytes = proc_listpids(PROC_ALL_PIDS, 0, NULL, 0);
    if (bytes <= 0) return;
    bytes += 256 * sizeof(pid_t);
    pid_t *pids = malloc((size_t)bytes);
    if (!pids) return;
    int count = proc_listpids(PROC_ALL_PIDS, 0, pids, bytes) / (int)sizeof(*pids);
    for (int i = 0; i < count; i++) signal_tool_group(leader, pids[i], sig);
    free(pids);
#else
    DIR *proc = opendir("/proc");
    if (!proc) return;
    struct dirent *entry;
    while ((entry = readdir(proc))) {
        char *end;
        long pid = strtol(entry->d_name, &end, 10);
        if (!*end && pid > 0 && pid <= INT_MAX) signal_tool_group(leader, (pid_t)pid, sig);
    }
    closedir(proc);
#endif
}

static int reap_worker(Turn *turn, int *status) {
    siginfo_t info = {0};
    if (waitid(P_PID, (id_t)turn->pid, &info, WEXITED | WNOHANG | WNOWAIT) != 0) {
        if (errno == EINTR) return 0;
        *status = 1 << 8;
        return 1;
    }
    if (!info.si_pid) return 0;

    /* Keep the dead worker's PID reserved until the last group cleanup. */
    if (atomic_load(&turn->session->cancelled) || info.si_code != CLD_EXITED) {
        kill(-turn->pid, SIGKILL);
        signal_turn_tools(turn->pid, SIGKILL);
    }
    while (waitpid(turn->pid, status, 0) < 0) {
        if (errno != EINTR) {
            *status = 1 << 8;
            break;
        }
    }
    return 1;
}

static void *run_turn(void *arg) {
    Turn *turn = arg;
    Session *session = turn->session;
    struct pollfd output = {.fd = turn->output, .events = POLLIN};
    StrBuf pending;
    sb_init(&pending);
    long long deadline = 0;
    int status = 0, reaped = 0;

    while (!reaped || output.fd >= 0) {
        if (!reaped && atomic_load(&session->cancelled)) {
            if (!deadline) {
                kill(turn->pid, SIGINT);
                signal_turn_tools(turn->pid, SIGTERM);
                deadline = now_ms() + 2500;
            } else if (now_ms() >= deadline) {
                kill(-turn->pid, SIGKILL);
            }
        }
        int ready = poll(&output, 1, 100);
        if (ready < 0 && errno == EINTR) continue;
        if (ready > 0) {
            if (output.revents & POLLIN) {
                if (read_lines(output.fd, &pending, handle_event, turn) == 0) output.fd = -1;
            } else if (output.revents & (POLLHUP | POLLERR | POLLNVAL)) output.fd = -1;
        } else if (reaped) {
            /* Descendants may still hold stdout after the agent has exited. */
            output.fd = -1;
        }
        if (!reaped) reaped = reap_worker(turn, &status);
    }
    if (pending.len) emit_event(turn, pending.data);
    sb_free(&pending);
    close(turn->output);
    close(turn->lock);

    int cancelled = atomic_load(&session->cancelled) || !strcmp(turn->stop, "cancelled");
    while (turn->tools) finish_tool(turn, &turn->tools, cancelled ? "cancelled" : "Tool did not finish", 1);
    /* Reap on the next prompt even if it arrives immediately after the reply. */
    atomic_store(&session->done, 1);
    int reached_limit = WIFEXITED(status) && !strcmp(turn->stop, "max_tokens") &&
                        (!turn->error || !strcmp(turn->error, "Response truncated (max_tokens reached)"));
    if (!cancelled && !reached_limit && (turn->error || !WIFEXITED(status) || WEXITSTATUS(status))) {
        reply_error(turn->id, -32603, "Internal error", turn->error ? turn->error : "Agent worker exited");
    } else {
        StrBuf result;
        sb_init(&result);
        sb_appendf(&result, "{\"stopReason\":\"%s\"", cancelled ? "cancelled" : turn->stop);
        long long total = turn->input + turn->output_tokens + turn->cached_read + turn->cached_write;
        if (total > 0) {
            sb_appendf(&result, ",\"usage\":{\"inputTokens\":%lld,\"outputTokens\":%lld,"
                               "\"cachedReadTokens\":%lld,\"cachedWriteTokens\":%lld,\"totalTokens\":%lld}",
                       turn->input, turn->output_tokens, turn->cached_read, turn->cached_write, total);
        }
        sb_append_char(&result, '}');
        reply(turn->id, result.data);
        sb_free(&result);
    }
    free(turn->error);
    free(turn->id);
    free(turn);
    return NULL;
}

static void reap_turn(Session *session) {
    if (session->running) {
        pthread_join(session->thread, NULL);
        session->running = 0;
        atomic_store(&session->done, 0);
    }
}

static void start_turn(Server *server, Session *session, const char *id, const StrBuf *prompt) {
    char *lock_path = util_path_join(session->paths.session_dir, ".acp.lock");
    int lock = open(lock_path, O_CREAT | O_RDWR | O_CLOEXEC, 0600);
    free(lock_path);
    if (lock < 0) {
        reply_error(id, -32603, "Could not open session lock", NULL);
        return;
    }
    if (flock(lock, LOCK_EX | LOCK_NB) != 0) {
        close(lock);
        reply_error(id, -32600, "Prompt already in progress", NULL);
        return;
    }
    int worker_lock = fcntl(lock, F_DUPFD_CLOEXEC, STDERR_FILENO + 1);
    FILE *input = tmpfile();
    int out[2] = {-1, -1};
    Turn *turn = calloc(1, sizeof(*turn));
    int err = -1;
    if (turn && worker_lock >= 0 && input && fwrite(prompt->data, 1, prompt->len, input) == prompt->len &&
        fseek(input, 0, SEEK_SET) == 0 && open_pipe(out) == 0) {
        posix_spawn_file_actions_t actions;
        posix_spawnattr_t attr;
        err = posix_spawn_file_actions_init(&actions);
        if (!err) {
            err = posix_spawnattr_init(&attr);
            if (!err) {
                sigset_t sigs;
                sigemptyset(&sigs);
                sigaddset(&sigs, SIGINT);
                sigaddset(&sigs, SIGTERM);
                sigaddset(&sigs, SIGPIPE);
                StrBuf session_arg;
                sb_init(&session_arg);
                sb_appendf(&session_arg, "--session=%s", session->id);
                char worker_arg[48];
                snprintf(worker_arg, sizeof(worker_arg), "--acp-worker=%d", worker_lock);
                server->argv[server->arg_count] = session_arg.data;
                server->argv[server->arg_count + 3] = worker_arg;
                err = posix_spawn_file_actions_addchdir_np(&actions, session->cwd);
                if (!err) err = posix_spawn_file_actions_adddup2(&actions, fileno(input), STDIN_FILENO);
                if (!err) err = posix_spawn_file_actions_adddup2(&actions, out[1], STDOUT_FILENO);
                if (!err) err = posix_spawn_file_actions_addclose(&actions, fileno(input));
                /* Use distinct descriptors so the inherited lock survives exec.
                 * The worker restores CLOEXEC before launching any tools. */
                if (!err) err = posix_spawn_file_actions_adddup2(&actions, lock, worker_lock);
                if (!err) err = posix_spawnattr_setsigdefault(&attr, &sigs);
                sigemptyset(&sigs);
                if (!err) err = posix_spawnattr_setsigmask(&attr, &sigs);
                if (!err) err = posix_spawnattr_setflags(&attr, POSIX_SPAWN_SETSID | POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_SETSIGMASK);
                if (!err) err = posix_spawn(&turn->pid, server->argv[0], &actions, &attr, server->argv, environ);
                sb_free(&session_arg);
                posix_spawnattr_destroy(&attr);
            }
            posix_spawn_file_actions_destroy(&actions);
        }
    }
    if (worker_lock >= 0) close(worker_lock);
    if (input) fclose(input);
    if (out[1] >= 0) close(out[1]);
    if (!err) {
        turn->session = session;
        turn->id = strdup(id);
        turn->output = out[0];
        turn->lock = lock;
        turn->stop = "end_turn";
        atomic_store(&session->cancelled, 0);
        atomic_store(&session->done, 0);
        if (turn->id && pthread_create(&session->thread, NULL, run_turn, turn) == 0) {
            session->running = 1;
            return;
        }
        kill(-turn->pid, SIGKILL);
        signal_turn_tools(turn->pid, SIGKILL);
        while (waitpid(turn->pid, NULL, 0) < 0 && errno == EINTR) {}
        free(turn->id);
    }
    free(turn);
    if (out[0] >= 0) close(out[0]);
    close(lock);
    reply_error(id, -32603, "Could not start agent worker", err > 0 ? strerror(err) : NULL);
}

static Session *find_session(Server *server, const char *sid) {
    for (Session *session = server->sessions; sid && session; session = session->next) {
        if (!strcmp(session->id, sid)) return session;
    }
    return NULL;
}

static int valid_sid(const char *sid) {
    return sid && *sid && strlen(sid) <= 128 && strcmp(sid, ".") && strcmp(sid, "..") &&
           sid[strspn(sid, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-")] == '\0';
}

static void free_session(Session *session) {
    store_session_paths_free(&session->paths);
    free(session->id);
    free(session->cwd);
    free(session);
}

static void open_session(Server *server, const char *id, JsonVal params, int resume) {
    char *path = json_get_string(params, "cwd");
    char *cwd = path && path[0] == '/' ? realpath(path, NULL) : NULL;
    char *sid = resume ? json_get_string(params, "sessionId") : session_new_id();
    free(path);
    struct stat st;
    if (!cwd || stat(cwd, &st) != 0 || !S_ISDIR(st.st_mode) || !valid_sid(sid)) {
        reply_error(id, -32602, "Invalid session ID or absolute working directory", NULL);
        free(cwd);
        free(sid);
        return;
    }
    if (json_array_len(json_get(params, "mcpServers")) > 0) {
        fprintf(stderr, "%s --acp: client MCP servers are unsupported\n", server->name);
    }
    if (find_session(server, sid)) {
        reply_error(id, -32600, "Session already active", NULL);
        free(cwd);
        free(sid);
        return;
    }
    Session *session = calloc(1, sizeof(*session));
    if (!session) {
        reply_error(id, -32603, "Could not allocate session", NULL);
        free(cwd);
        free(sid);
        return;
    }
    session->id = sid;
    session->cwd = cwd;
    /* Go and Rust trim leading mapped dashes. Keep C's existing project paths. */
    const char *project = cwd;
    if (strcmp(server->name, "cagent")) {
        project += strcspn(cwd, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._");
    }
    session->paths = store_session_paths_for(server->home, project, sid);
    if (resume && (stat(session->paths.session_dir, &st) != 0 || !S_ISDIR(st.st_mode))) {
        reply_error(id, -32002, "Session not found", NULL);
        free_session(session);
        return;
    }
    if (!resume && (util_mkdirs(session->paths.base_dir, 0700) != 0 || mkdir(session->paths.session_dir, 0700) != 0)) {
        reply_error(id, -32603, "Could not create session", NULL);
        free_session(session);
        return;
    }
    session->next = server->sessions;
    server->sessions = session;
    StrBuf result;
    sb_init(&result);
    sb_append_char(&result, '{');
    if (!resume) {
        sb_append(&result, "\"sessionId\":");
        sb_append_json_string(&result, sid);
        sb_append_char(&result, ',');
    }
    sb_append(&result, server->models.data);
    sb_append_char(&result, '}');
    reply(id, result.data);
    sb_free(&result);
}

static int build_prompt(JsonVal params, StrBuf *prompt) {
    JsonVal blocks = json_get(params, "prompt");
    if (blocks.type != JSON_ARRAY) return -1;
    for (int i = 0, count = json_array_len(blocks); i < count; i++) {
        JsonVal block = json_array_get(blocks, i);
        char *type = json_get_string(block, "type");
        if (!type) return -1;
        char *text = NULL;
        if (prompt->len) sb_append_char(prompt, '\n');
        if (!strcmp(type, "text")) {
            text = json_get_string(block, "text");
            if (text) sb_append(prompt, text);
        } else if (!strcmp(type, "resource_link")) {
            text = json_get_string(block, "uri");
            if (text) sb_appendf(prompt, "@%s", !strncmp(text, "file://", 7) ? text + 7 : text);
        } else if (!strcmp(type, "resource")) {
            JsonVal resource = json_get(block, "resource");
            text = json_get_string(resource, "text");
            char *uri = json_get_string(resource, "uri");
            if (text) sb_appendf(prompt, "<context uri=\"%s\">%s</context>", uri ? uri : "", text);
            free(uri);
        }
        free(type);
        if (!text) return -1;
        free(text);
    }
    return prompt->len && prompt->data[strspn(prompt->data, " \r\n\t")] ? 0 : -1;
}

static void handle_request(void *ctx, const char *line) {
    Server *server = ctx;
    if (!line[strspn(line, " \r\t")]) return;
    JsonParse doc = json_parse_root(line);
    if (doc.error) {
        reply_error("null", -32700, "Parse error", NULL);
        return;
    }
    JsonVal request_id = json_get(doc.val, "id");
    char *id = NULL;
    if (request_id.type == JSON_STRING || request_id.type == JSON_NUMBER) {
        id = strndup(request_id.src + request_id.start, request_id.end - request_id.start);
    }
    char *version = json_get_string(doc.val, "jsonrpc");
    char *method = json_get_string(doc.val, "method");
    JsonVal params = json_get(doc.val, "params");
    if (doc.val.type != JSON_OBJECT || !version || strcmp(version, "2.0") || !method ||
        (request_id.type != JSON_NULL && !id)) {
        reply_error(id ? id : "null", -32600, "Invalid request", NULL);
    } else if (!strcmp(method, "session/cancel")) {
        char *sid = json_get_string(params, "sessionId");
        Session *session = find_session(server, sid);
        if (session && session->running) atomic_store(&session->cancelled, 1);
        free(sid);
        if (id) reply(id, "{}");
    } else if (!id) {
        /* Notifications have no response. */
    } else if (!strcmp(method, "initialize")) {
        reply(id, "{\"protocolVersion\":1,\"agentCapabilities\":{"
                  "\"loadSession\":false,\"promptCapabilities\":{\"embeddedContext\":true},"
                  "\"sessionCapabilities\":{\"resume\":{}}},\"authMethods\":[]}");
    } else if (!strcmp(method, "session/new") || !strcmp(method, "session/resume")) {
        open_session(server, id, params, !strcmp(method, "session/resume"));
    } else if (!strcmp(method, "session/prompt")) {
        char *sid = json_get_string(params, "sessionId");
        Session *session = find_session(server, sid);
        if (!valid_sid(sid)) reply_error(id, -32602, "Invalid session ID", NULL);
        else if (!session) reply_error(id, -32002, "Session not found", NULL);
        else if (server->auth_missing) reply_error(id, -32000, "Authentication required: no API key configured", NULL);
        else {
            if (atomic_load(&session->done)) reap_turn(session);
            if (session->running) reply_error(id, -32600, "Prompt already in progress", NULL);
            else {
                StrBuf prompt;
                sb_init(&prompt);
                if (build_prompt(params, &prompt) != 0) reply_error(id, -32602, "Expected a non-empty prompt with text or text resources", NULL);
                else start_turn(server, session, id, &prompt);
                sb_free(&prompt);
            }
        }
        free(sid);
    } else {
        reply_error(id, -32601, "Method not found", NULL);
    }
    free(version);
    free(method);
    free(id);
}

static char *absolute_home(const char *home) {
    if (home && *home == '/') return strdup(home);
    char *cwd = getcwd(NULL, 0);
    if (!cwd) return NULL;
    char *path = util_path_join(cwd, home && *home ? home : ".");
    free(cwd);
    return path;
}

int acp_worker_arg(const char *arg) {
    const char prefix[] = "--acp-worker=";
    if (strncmp(arg, prefix, sizeof(prefix) - 1)) return 0;
    char *end;
    long fd = strtol(arg + sizeof(prefix) - 1, &end, 10);
    if (*end || fd <= STDERR_FILENO || fd > INT_MAX) return -1;
    int flags = fcntl((int)fd, F_GETFD);
    return flags >= 0 && fcntl((int)fd, F_SETFD, flags | FD_CLOEXEC) == 0 ? 1 : -1;
}

int acp_run(const char *exe, const char *const *args, size_t arg_count,
            const char *model, const char *home, const char *name, int auth_missing) {
    srand((unsigned int)time(NULL) ^ (unsigned int)getpid());
    char *basedir = absolute_home(home);
    char **argv = calloc(arg_count + 7, sizeof(*argv));
    if (!basedir || !argv) {
        free(basedir);
        free(argv);
        return 1;
    }
    /* The worker inherits the configured engine flags and uses its own store. */
    if (setenv("BASH_AGENT_HOME", basedir, 1) != 0) {
        free(basedir);
        free(argv);
        return 1;
    }
    argv[0] = (char *)exe;
    for (size_t i = 0; i < arg_count; i++) argv[i + 1] = (char *)args[i];
    argv[arg_count + 2] = "--output-format";
    argv[arg_count + 3] = "stream-json";

    int stdout_flags = fcntl(STDOUT_FILENO, F_GETFL);
    if (stdout_flags < 0 || fcntl(STDOUT_FILENO, F_SETFL, stdout_flags | O_NONBLOCK) < 0) {
        free(basedir);
        free(argv);
        return 1;
    }
    Server server = {.name = name, .home = basedir, .argv = argv, .arg_count = arg_count + 1,
                     .auth_missing = auth_missing};
    sb_init(&server.models);
    sb_append(&server.models, "\"models\":{\"currentModelId\":");
    sb_append_json_string(&server.models, model);
    sb_append(&server.models, ",\"availableModels\":[{\"modelId\":");
    sb_append_json_string(&server.models, model);
    sb_append(&server.models, ",\"name\":");
    sb_append_json_string(&server.models, model);
    sb_append(&server.models, "}]}");

    struct sigaction handler = {.sa_handler = shutdown_handler, .sa_flags = SA_ONSTACK};
    struct sigaction ignore = {.sa_handler = SIG_IGN};
    sigemptyset(&handler.sa_mask);
    sigemptyset(&ignore.sa_mask);
    sigaction(SIGINT, &handler, NULL);
    sigaction(SIGTERM, &handler, NULL);
    sigaction(SIGPIPE, &ignore, NULL);

    struct pollfd io[] = {
        {.fd = STDIN_FILENO, .events = POLLIN},
        {.fd = STDOUT_FILENO, .events = POLLOUT},
    };
    StrBuf pending;
    sb_init(&pending);
    while (!shutdown_requested && !atomic_load(&output_failed)) {
        for (Session *s = server.sessions; s; s = s->next) {
            if (atomic_load(&s->done)) reap_turn(s);
        }
        io[1].fd = has_output() ? STDOUT_FILENO : -1;
        int ready = poll(io, 2, 100);
        if (ready < 0) {
            if (errno == EINTR) continue;
            break;
        }
        if (io[0].revents & POLLIN) {
            ssize_t len = read_lines(STDIN_FILENO, &pending, handle_request, &server);
            if (!len || (len < 0 && errno != EINTR && errno != EAGAIN)) break;
        } else if (io[0].revents) break;
        if (io[1].revents & POLLOUT) flush_output();
        else if (io[1].revents) break;
    }
    if (pending.len && !shutdown_requested) handle_request(&server, pending.data);
    sb_free(&pending);

    for (Session *s = server.sessions; s; s = s->next) atomic_store(&s->cancelled, 1);
    while (server.sessions) {
        Session *session = server.sessions;
        server.sessions = session->next;
        reap_turn(session);
        free_session(session);
    }
    /* A connected client can still receive the final cancelled reply. */
    io[1].fd = STDOUT_FILENO;
    long long flush_deadline = now_ms() + 1000;
    while (!atomic_load(&output_failed) && has_output()) {
        long long remaining = flush_deadline - now_ms();
        if (remaining <= 0) break;
        int ready = poll(&io[1], 1, (int)remaining);
        if (ready > 0 && (io[1].revents & POLLOUT)) flush_output();
        else if (ready >= 0 || errno != EINTR) break;
    }
    while (output_head) release_frame();
    fcntl(STDOUT_FILENO, F_SETFL, stdout_flags);
    sb_free(&server.models);
    free(argv);
    free(basedir);
    return 0;
}
