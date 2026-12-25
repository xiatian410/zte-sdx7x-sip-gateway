/* SPDX-License-Identifier: GPL-3.0-only
 * Transport only: QRTR datagrams <-> bounded hex lines. Policy lives in ucode.
 * A procd transport instance retains descriptors across ucode policy restarts.
 */
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/qrtr.h>
#include <poll.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/random.h>
#include <sys/file.h>
#include <sys/inotify.h>
#include <sys/syscall.h>
#include <limits.h>
#include <unistd.h>

#ifndef SYS_pidfd_open
#define SYS_pidfd_open 434
#endif
#define NFD 3
static unsigned watched_pids[2];
static char epoch[33];
#define MAX_PACKET 4096
#define MAX_LINE (2 * MAX_PACKET + 100)
static int hexval(int c)
{
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

/* Write complete newline-terminated records directly to STDOUT_FILENO so musl
 * 1 KiB stdio buffering never splits a long RX hex frame into a torn tail when
 * the non-blocking events FIFO fills while policy is restarting. */
static int emit_raw(const char *buf, size_t len)
{
    ssize_t w = write(STDOUT_FILENO, buf, len);
    if (w == (ssize_t)len) return 0;
    if (w < 0 && errno == EAGAIN) return 0;
    return -1;
}

static int emitf(const char *fmt, ...) __attribute__((format(printf, 1, 2)));
static int emitf(const char *fmt, ...)
{
    char buf[256];
    va_list ap;
    va_start(ap, fmt);
    int n = vsnprintf(buf, sizeof(buf), fmt, ap);
    va_end(ap);
    if (n < 0 || (size_t)n >= sizeof(buf)) return -1;
    return emit_raw(buf, (size_t)n);
}

static int command(char *line, struct pollfd *pfd)
{
    if (!strcmp(line, "SYNC")) {
        if (emitf("EPOCH %s\n", epoch)) return -1;
        for (unsigned i = 0; i < NFD; i++) {
            struct sockaddr_qrtr me;
            socklen_t ml = sizeof(me);
            if (getsockname(pfd[i+1].fd, (struct sockaddr *)&me, &ml)) return -1;
            if (emitf("BOUND %u %u %u\n", i, me.sq_node, me.sq_port)) return -1;
        }
        return 0;
    }
    unsigned index, pid;
    char remainder;
    if (sscanf(line,"WATCH %u %u %c",&index,&pid,&remainder) == 2) {
        if (index > 1 || pid > INT_MAX || pid == 1) return -1;
        struct pollfd *entry = &pfd[NFD+2+index];
        if (entry->fd >= 0) close(entry->fd);
        entry->fd = -1; entry->events = POLLIN;
        watched_pids[index] = pid;
        if (pid) {
            entry->fd = syscall(SYS_pidfd_open,pid,0);
            if (entry->fd < 0) {
                if (errno != ESRCH) return -1;
                if (emitf("EXIT %u %u\n", index, pid)) return -1;
            }
        }
        return 0;
    }
    unsigned id, node, port;
    char hex[MAX_LINE], tail;
    if (sscanf(line, "%u %u %u %8291s %c", &id, &node, &port, hex, &tail) != 4 || id >= NFD) return -1;
    size_t len = strlen(hex);
    if (!len || (len & 1) || len > MAX_PACKET * 2) return -1;
    uint8_t pkt[MAX_PACKET];
    for (size_t i = 0; i < len / 2; i++) {
        int a = hexval(hex[i*2]), b = hexval(hex[i*2+1]);
        if (a < 0 || b < 0) return -1;
        pkt[i] = (a << 4) | b;
    }
    struct sockaddr_qrtr dst = { .sq_family = AF_QIPCRTR, .sq_node = node, .sq_port = port };
    if (sendto(pfd[id+1].fd, pkt, len / 2, 0, (struct sockaddr *)&dst, sizeof(dst)) != (ssize_t)(len / 2)) return -1;
    return 0;
}

int main(int argc, char **argv)
{
    unsigned char identity[16];
    if (getrandom(identity,sizeof(identity),0) != sizeof(identity)) return 1;
    for (unsigned i = 0; i < sizeof(identity); i++) snprintf(epoch+i*2,3,"%02x",identity[i]);
    int fifo_mode = argc == 3 && !strcmp(argv[1], "--fifo");
    char lockpath[512], commands[512], events_path[512], ports_path[512];
    char porttext[3][16];
    char *fifo_argv[6] = {argv[0], lockpath, porttext[0], porttext[1], porttext[2], NULL};
    if (fifo_mode) {
        if (strlen(argv[2]) > 400) return 2;
        snprintf(lockpath,sizeof(lockpath),"%s/servreg.lock",argv[2]);
        snprintf(commands,sizeof(commands),"%s/servreg.commands",argv[2]);
        snprintf(events_path,sizeof(events_path),"%s/servreg.events",argv[2]);
        snprintf(ports_path,sizeof(ports_path),"%s/servreg-ports.txt",argv[2]);
        argv = fifo_argv;
        argc = 2;
    }
    if (argc != 2 && argc != 5) return 2;
    int lockfd = open(argv[1], O_CREAT | O_RDWR | O_CLOEXEC, 0600);
    if (lockfd < 0 || flock(lockfd, LOCK_EX | LOCK_NB)) { perror("relay lock"); return 1; }
    if (fifo_mode) {
        FILE *ports = fopen(ports_path,"r");
        if (ports) {
            unsigned a,b,c;
            if (fscanf(ports,"%u %u %u",&a,&b,&c) != 3) return 1;
            fclose(ports);
            snprintf(porttext[0],16,"%u",a);snprintf(porttext[1],16,"%u",b);snprintf(porttext[2],16,"%u",c);
            argc = 5;
        } else if (errno != ENOENT) return 1;
        int in = open(commands,O_RDWR|O_NONBLOCK|O_CLOEXEC|O_NOFOLLOW);
        int out = open(events_path,O_RDWR|O_NONBLOCK|O_CLOEXEC|O_NOFOLLOW);
        if (in < 0 || out < 0 || dup2(in,0) < 0 || dup2(out,1) < 0) return 1;
        close(in);close(out);
    }
    struct pollfd pfd[NFD+4] = { { .fd = STDIN_FILENO, .events = POLLIN } };
    pfd[NFD+2].fd = pfd[NFD+3].fd = -1;
    if (emitf("EPOCH %s\n", epoch)) return 1;
    for (unsigned i = 0; i < NFD; i++) {
        int fd = socket(AF_QIPCRTR, SOCK_DGRAM | SOCK_CLOEXEC, 0);
        if (fd < 0) { perror("qrtr socket"); return 1; }
        pfd[i+1] = (struct pollfd){ .fd = fd, .events = POLLIN };
        struct sockaddr_qrtr me;
        socklen_t ml = sizeof(me);
        if (getsockname(fd, (struct sockaddr *)&me, &ml)) return 1;
        unsigned long requested = 0;
        if (argc == 5) {
            char *end;
            requested = strtoul(argv[i+2], &end, 10);
            if (*end || requested < 0x4000 || requested >= QRTR_PORT_CTRL) return 2;
            struct sockaddr_qrtr addr = { .sq_family = AF_QIPCRTR, .sq_node = me.sq_node, .sq_port = requested };
            if (bind(fd, (struct sockaddr *)&addr, sizeof(addr))) { perror("restore QRTR endpoint"); return 1; }
        }
        struct qrtr_ctrl_pkt dummy = { .cmd = QRTR_TYPE_NEW_LOOKUP, .server.service = UINT32_MAX };
        struct sockaddr_qrtr ctrl = { .sq_family = AF_QIPCRTR, .sq_node = me.sq_node, .sq_port = QRTR_PORT_CTRL };
        if (!requested && sendto(fd, &dummy, sizeof(dummy), 0, (struct sockaddr *)&ctrl, sizeof(ctrl)) != sizeof(dummy)) return 1;
        ml = sizeof(me);
        if (getsockname(fd, (struct sockaddr *)&me, &ml) || !me.sq_port) return 1;
        if (emitf("BOUND %u %u %u\n", i, me.sq_node, me.sq_port)) return 1;
    }
    if (fifo_mode) {
        char tmp[520];snprintf(tmp,sizeof(tmp),"%s.new",ports_path);
        FILE *ports = fopen(tmp,"w");
        if (!ports) return 1;
        for (unsigned i = 0; i < NFD; i++) {
            struct sockaddr_qrtr me;socklen_t ml=sizeof(me);
            if (getsockname(pfd[i+1].fd,(struct sockaddr *)&me,&ml)) return 1;
            fprintf(ports,"%u\n",me.sq_port);
        }
        if (fclose(ports) || rename(tmp,ports_path)) return 1;
    }
    int notify = inotify_init1(IN_CLOEXEC);
    if (notify < 0 || inotify_add_watch(notify, "/tmp", IN_CREATE | IN_DELETE | IN_MOVED_TO | IN_MOVED_FROM | IN_CLOSE_WRITE) < 0 ||
        inotify_add_watch(notify, "/dev", IN_CREATE | IN_DELETE | IN_MOVED_TO | IN_MOVED_FROM) < 0) return 1;
    pfd[NFD+1] = (struct pollfd){ .fd = notify, .events = POLLIN };
    char line[MAX_LINE];
    size_t used = 0;
    for (;;) {
        if (poll(pfd, NFD+4, -1) < 0) { if (errno == EINTR) continue; return 1; }
        if (pfd[0].revents & POLLIN) {
            char buf[1024];
            ssize_t n = read(STDIN_FILENO, buf, sizeof(buf));
            if (n <= 0) break;
            for (ssize_t j = 0; j < n; j++) {
                if (buf[j] == '\n') {
                    line[used] = 0;
                    if (command(line, pfd)) { fprintf(stderr, "invalid relay command or send failure\n"); return 1; }
                    used = 0;
                } else {
                    if (used + 1 >= sizeof(line)) return 1;
                    line[used++] = buf[j];
                }
            }
        }
        if (pfd[0].revents & (POLLHUP | POLLERR | POLLNVAL)) break;
        if (pfd[NFD+1].revents & POLLIN) {
            char events[8192] __attribute__((aligned(__alignof__(struct inotify_event))));
            ssize_t n = read(notify, events, sizeof(events));
            if (n < 0) return 1;
            for (size_t p = 0; p + sizeof(struct inotify_event) <= (size_t)n;) {
                struct inotify_event *ev = (struct inotify_event *)(events + p);
                if ((ev->mask & IN_Q_OVERFLOW) || (ev->len &&
                    (!strcmp(ev->name, "mbb_agm_server_ready") || !strcmp(ev->name, "aud_pasthru_modem")))) {
                    if (emit_raw("AUDIO\n", 6)) return 1;
                }
                p += sizeof(*ev) + ev->len;
            }
        }
        for (unsigned i = 0; i < 2; i++) {
            struct pollfd *entry = &pfd[NFD+2+i];
            if (entry->fd >= 0 && entry->revents) {
                if (emitf("EXIT %u %u\n", i, watched_pids[i])) return 1;
                close(entry->fd);entry->fd = -1;
            }
        }
        for (unsigned i = 0; i < NFD; i++) {
            if (pfd[i+1].revents & (POLLERR | POLLNVAL)) return 1;
            if (!(pfd[i+1].revents & POLLIN)) continue;
            uint8_t buf[MAX_PACKET];
            struct sockaddr_qrtr from;
            struct iovec iov = { .iov_base = buf, .iov_len = sizeof(buf) };
            struct msghdr msg = { .msg_name = &from, .msg_namelen = sizeof(from), .msg_iov = &iov, .msg_iovlen = 1 };
            ssize_t n = recvmsg(pfd[i+1].fd, &msg, 0);
            if (n < 0 || (msg.msg_flags & MSG_TRUNC)) return 1;
            static const char hexchars[] = "0123456789abcdef";
            char out[MAX_LINE];
            int hdr = snprintf(out, sizeof(out), "RX %u %u %u ", i, from.sq_node, from.sq_port);
            if (hdr < 0 || (size_t)hdr + (size_t)n * 2 + 1 >= sizeof(out)) return 1;
            size_t pos = (size_t)hdr;
            for (ssize_t j = 0; j < n; j++) {
                out[pos++] = hexchars[buf[j] >> 4];
                out[pos++] = hexchars[buf[j] & 0x0f];
            }
            out[pos++] = '\n';
            if (emit_raw(out, pos)) return 1;
        }
    }
    for (unsigned i = 1; i <= NFD; i++) close(pfd[i].fd);
    return 0;
}
