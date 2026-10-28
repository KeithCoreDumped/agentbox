// Isolated acceptance fixture: run an actual launcher below a foreign listener.
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <linux/filter.h>
#include <linux/seccomp.h>
#include <poll.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/prctl.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

int main(int argc, char **argv) {
#ifdef UV_HELPER_WRAPPER
    (void)argc;
    struct sock_filter b[] = {
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, nr)),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, SYS_seccomp, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ERRNO|EPERM),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ALLOW)
    };
    struct sock_fprog p = {.len=4, .filter=b};
    if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) ||
        syscall(SYS_seccomp, SECCOMP_SET_MODE_FILTER, 0, &p)) return 98;
    execv("/usr/local/bin/agentbox-exec-real", argv);
    return 96;
#else
    if (argc < 3) return 99;
    int deny = !strcmp(argv[1], "deny");
    struct sock_filter b[] = {
        BPF_STMT(BPF_LD|BPF_W|BPF_ABS, offsetof(struct seccomp_data, nr)),
        BPF_JUMP(BPF_JMP|BPF_JEQ|BPF_K, deny ? SYS_seccomp : SYS_linkat, 0, 1),
        BPF_STMT(BPF_RET|BPF_K, deny ? SECCOMP_RET_ERRNO|EPERM : SECCOMP_RET_USER_NOTIF),
        BPF_STMT(BPF_RET|BPF_K, SECCOMP_RET_ALLOW)
    };
    struct sock_fprog p = {.len=4, .filter=b};
    if (prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)) return 98;
    int fd = syscall(SYS_seccomp, SECCOMP_SET_MODE_FILTER,
                     deny ? 0 : SECCOMP_FILTER_FLAG_NEW_LISTENER, &p);
    if (fd < 0) { perror("fixture listener"); return 97; }
    if (deny) { execvp(argv[2], argv+2); return 96; }
    pid_t child = fork();
    if (child == 0) { close(fd); execvp(argv[2], argv+2); _exit(96); }
    if (child < 0) return 95;
    fcntl(fd, F_SETFL, O_NONBLOCK);
    int status;
    while (waitpid(child, &status, WNOHANG) == 0) {
        struct pollfd pollfd = {.fd=fd, .events=POLLIN};
        if (fd < 0 || !strcmp(argv[1], "silent")) { usleep(10000); continue; }
        if (poll(&pollfd, 1, 100) <= 0) continue;
        struct seccomp_notif n = {0};
        if (ioctl(fd, SECCOMP_IOCTL_NOTIF_RECV, &n)) continue;
        if (!strcmp(argv[1], "close")) { close(fd); fd=-1; continue; }
        struct seccomp_notif_resp r = {.id=n.id, .error=-EPERM};
        if (!strcmp(argv[1], "continue")) {
            r.error=0; r.flags=SECCOMP_USER_NOTIF_FLAG_CONTINUE;
        }
        ioctl(fd, SECCOMP_IOCTL_NOTIF_SEND, &r);
    }
    if (fd >= 0) close(fd);
    return WIFEXITED(status) ? WEXITSTATUS(status) : 128+WTERMSIG(status);
#endif
}
