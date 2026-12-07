/* devmonitor engine launcher for macOS (DevmonitorEngine.app/Contents/MacOS/devmonitor-engine).
 *
 * macOS Local Network privacy blocks LAN access of launchd agents that are no app:
 * Homebrew's python has no bundle, so it never appears in the Local Network list and
 * its pushes fail with EHOSTUNREACH. This launcher lives in a signed app bundle with
 * NSLocalNetworkUsageDescription and starts the engine as its CHILD (posix_spawn, not
 * exec): the app stays the responsible process, so the permission can be granted once
 * under System Settings > Privacy & Security > Local Network ("devmonitor").
 *
 * Usage: devmonitor-engine <absolute path of bin/devmonitor> run
 */
#include <errno.h>
#include <signal.h>
#include <spawn.h>
#include <stdio.h>
#include <sys/wait.h>
#include <unistd.h>

extern char **environ;
static pid_t child = -1;

static void forward(int sig) {
    if (child > 0) kill(child, sig);
}

int main(int argc, char **argv) {
    if (argc < 2) {
        fprintf(stderr, "usage: %s <program> [args...]\n", argv[0]);
        return 64;
    }
    signal(SIGTERM, forward);
    signal(SIGINT, forward);
    signal(SIGHUP, forward);
    int rc = posix_spawn(&child, argv[1], NULL, NULL, argv + 1, environ);
    if (rc != 0) {
        fprintf(stderr, "devmonitor-engine: cannot start %s: errno %d\n", argv[1], rc);
        return 71;
    }
    int status;
    while (waitpid(child, &status, 0) < 0) {
        if (errno != EINTR) return 70;
    }
    return WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status);
}
