// sh is as much of a shell as the tests' scripts use, for `sh -c script`:
// commands joined by ; & and &&, 'quoted' words, $!, a (subshell), one input
// redirection each ({n}<file or {n}<&{n}), and the builtins : cd exec kill
// read. Anything else ends it with status 97 and a line on stderr.
#include <ctype.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

struct command {
	char *argv[16];
	int argc;
	char *inner; // a subshell's script
	char *from;  // the redirection's file, or &n
	int to;      // the descriptor it becomes
};

static const char *at;  // the script from the next unread character on
static pid_t last;      // $!
static int status;

static void run(const char *script);

static void fail(const char *why) {
	dprintf(2, "testjail sh: %s at: %s\n", why, at);
	_exit(97);
}

static void blanks(void) {
	while (*at == ' ') at++;
}

// word is the next word, unquoted.
static char *word(void) {
	blanks();
	char *made = malloc(strlen(at) + 32), *end = made; // $! alone grows
	const char *begin = at;
	while (*at && !strchr(" ;&<()", *at)) {
		if (*at == '\'') {
			for (at++; *at != '\''; *end++ = *at++)
				if (!*at) fail("open quote");
			at++;
		} else if (*at == '\\' && at[1]) {
			at++;
			*end++ = *at++;
		} else if (at[0] == '$' && at[1] == '!') {
			if (end != made) fail("$! inside a word");
			end += sprintf(end, "%d", (int)last);
			at += 2;
		} else if (strchr("$`\"\\|>*?[#\n", *at)) {
			fail("unsupported character");
		} else {
			*end++ = *at++;
		}
	}
	if (at == begin) fail("no word");
	*end = 0;
	return made;
}

// inner is the script between the parentheses at starts with.
static char *inner(void) {
	const char *begin = ++at;
	while (*at && *at != ')') {
		if (*at == '(' || *at == '\'') fail("unsupported in a subshell");
		at++;
	}
	if (!*at) fail("open parenthesis");
	return strndup(begin, (size_t)(at++ - begin));
}

static struct command parse(void) {
	struct command c = {0};
	blanks();
	if (*at == '(') c.inner = inner();
	for (blanks(); *at && !strchr(";&", *at); blanks()) {
		int to = 0;
		if (isdigit(at[0]) && at[1] == '<') to = *at++ - '0';
		if (*at == '<') {
			if (c.from) fail("second redirection");
			at++;
			c.to = to;
			if (*at == '&') {
				if (!isdigit(at[1])) fail("no descriptor");
				c.from = strndup(at, 2);
				at += 2;
			} else {
				c.from = word();
			}
			continue;
		}
		if (c.inner || c.argc == 15) fail("too many words");
		c.argv[c.argc++] = word();
	}
	if (!c.argc && !c.inner) fail("no command");
	return c;
}

static int line(int fd) {
	char c;
	while (read(fd, &c, 1) == 1)
		if (c == '\n') return 0;
	return 1;
}

// execute runs c, in this process when it is c's own.
static int execute(struct command c, int own) {
	int fd = -1;
	if (c.from) {
		fd = *c.from == '&' ? dup(c.from[1] - '0') : open(c.from, O_RDONLY);
		if (fd < 0) {
			dprintf(2, "testjail sh: %s: cannot open\n", c.from);
			return 1;
		}
	}
	const char *name = c.inner ? "" : c.argv[0];
	int done = -1;
	if (!strcmp(name, ":")) {
		done = 0;
	} else if (!strcmp(name, "read")) {
		done = line(fd < 0 ? 0 : fd);
	} else if (!strcmp(name, "cd") && c.argc == 2) {
		done = chdir(c.argv[1]) != 0;
	} else if (!strcmp(name, "kill") && c.argc == 2) {
		pid_t pid = atoi(c.argv[1]);
		if (pid <= 0) fail("kill of no process");
		done = kill(pid, SIGTERM) != 0;
	} else if (!strcmp(name, "exec")) {
		if (c.argc != 1 || fd < 0) fail("exec of a program");
		done = dup2(fd, c.to) < 0;
	}
	if (done >= 0) {
		if (fd >= 0 && !(name[0] == 'e' && fd == c.to)) close(fd);
		return done;
	}
	pid_t child = own ? 0 : fork();
	if (child < 0) fail("cannot fork");
	if (child > 0) {
		int ended;
		if (fd >= 0) close(fd);
		while (waitpid(child, &ended, 0) < 0) {}
		return WIFEXITED(ended) ? WEXITSTATUS(ended) : 128 + WTERMSIG(ended);
	}
	if (fd >= 0 && fd != c.to) {
		dup2(fd, c.to);
		close(fd);
	}
	if (c.inner) {
		run(c.inner);
		_exit(status);
	}
	execvp(name, c.argv);
	dprintf(2, "testjail sh: %s: cannot run\n", name);
	_exit(127);
}

static void run(const char *script) {
	int joined = 0; // to the command before it, by &&
	at = script;
	for (blanks(); *at; blanks()) {
		struct command c = parse();
		int both = at[0] == '&' && at[1] == '&', behind = *at == '&' && !both;
		if (behind && joined) fail("a list in the background");
		if (*at) at += both ? 2 : 1;
		if (behind) {
			if ((last = fork()) < 0) fail("cannot fork");
			if (!last) {
				int none = open("/dev/null", O_RDONLY);
				dup2(none, 0);
				close(none);
				_exit(execute(c, 1));
			}
			status = 0;
		} else if (!joined || !status) {
			status = execute(c, 0);
		}
		joined = both;
	}
}

int main(int argc, char **argv) {
	if (argc < 3 || strcmp(argv[1], "-c")) {
		at = "";
		fail("not started as sh -c script");
	}
	run(argv[2]);
	return status;
}
