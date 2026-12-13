/*
 * Cloud SQL for MySQL's Vertex AI integration (#2428): the loadable
 * function behind mysql.ml_embedding and mysql.ml_predict_row
 * (init.sql). It sends each call to CloudBurrow's Cloud SQL model gateway
 * (cmd/cloudburrow/cloudsqlml.go), which answers from the instance's local
 * Agent Platform models and never calls Google, and returns its answer, or
 * raises the gateway's error as the statement's error.
 *
 * Written for CloudBurrow (Apache-2.0). It includes no MySQL header: the
 * loadable function interface's two structures are declared here from
 * MySQL's documented ABI ("Adding a Loadable Function", MySQL 8.0/8.4
 * reference manual), so nothing of MySQL's GPL sources is copied.
 *
 * The server's settings come from its environment, set by
 * components.WithCloudSQLMySQLML: CLOUDSQL_ML_GATEWAY (http://host:port/token),
 * CLOUDSQL_ML_SERVER, CLOUDSQL_ML_PROJECT and CLOUDSQL_ML_REGION.
 */
#include <errno.h>
#include <netdb.h>
#include <stdbool.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <unistd.h>

enum Item_result { INVALID_RESULT = -1, STRING_RESULT = 0, REAL_RESULT, INT_RESULT, ROW_RESULT, DECIMAL_RESULT };

typedef struct UDF_ARGS {
	unsigned int arg_count;
	enum Item_result *arg_type;
	char **args;
	unsigned long *lengths;
	char *maybe_null;
	char **attributes;
	unsigned long *attribute_lengths;
	void *extension;
} UDF_ARGS;

typedef struct UDF_INIT {
	bool maybe_null;
	unsigned int decimals;
	unsigned long max_length;
	char *ptr;
	bool const_item;
	void *extension;
} UDF_INIT;

/* mysqld's own error reporting, mysys's my_message(uint, const char *,
 * myf), which a loaded function may call: the statement then fails with
 * str as its message. MySQL 8 builds mysys as C++, so the symbol is the
 * mangled name. Weak, so the library still loads where mysqld does not
 * export it; the function then returns NULL. */
extern void cloudsql_my_message(unsigned int my_err, const char *str, int my_flags) __asm__("_Z10my_messagejPKci")
    __attribute__((weak));

/* ER_SIGNAL_EXCEPTION: SQLSTATE HY000, as a SIGNAL of a stored routine. */
#define CLOUDSQL_ML_ERRNO 1644
#define CLOUDSQL_ML_TIMEOUT_S 900
#define CLOUDSQL_ML_MAX_REPLY (64UL << 20)

typedef struct {
	char *buf;
	size_t len, cap;
} sbuf;

static int sb_add(sbuf *b, const char *s, size_t n) {
	if (b->len + n + 1 > b->cap) {
		size_t c = b->cap ? b->cap : 1024;
		while (c < b->len + n + 1)
			c *= 2;
		char *nb = realloc(b->buf, c);
		if (!nb)
			return -1;
		b->buf = nb;
		b->cap = c;
	}
	memcpy(b->buf + b->len, s, n);
	b->len += n;
	b->buf[b->len] = 0;
	return 0;
}

static int sb_str(sbuf *b, const char *s) { return sb_add(b, s, strlen(s)); }

/* sb_query adds name=value, value percent-encoded. */
static int sb_query(sbuf *b, const char *name, const char *v, size_t n) {
	static const char hex[] = "0123456789ABCDEF";
	if (b->len && b->buf[b->len - 1] != '?' && sb_str(b, "&"))
		return -1;
	if (sb_str(b, name) || sb_str(b, "="))
		return -1;
	for (size_t i = 0; i < n; i++) {
		unsigned char c = (unsigned char)v[i];
		char e[3];
		if ((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~') {
			if (sb_add(b, (const char *)&v[i], 1))
				return -1;
			continue;
		}
		e[0] = '%';
		e[1] = hex[c >> 4];
		e[2] = hex[c & 15];
		if (sb_add(b, e, 3))
			return -1;
	}
	return 0;
}

static const char *env(const char *name) {
	const char *v = getenv(name);
	return v ? v : "";
}

/* fail reports msg as the statement's error. */
static void fail(const char *msg, unsigned char *error) {
	if (cloudsql_my_message)
		cloudsql_my_message(CLOUDSQL_ML_ERRNO, msg, 0);
	*error = 1;
}

/* post sends body to the gateway's path with query, HTTP/1.0, and reads
 * the answer: its status and body (malloc'd), or -1 with why in err. */
static int post(const char *path, const char *query, const char *body, size_t blen, int *status, sbuf *reply, char *err, size_t errlen) {
	const char *gw = env("CLOUDSQL_ML_GATEWAY");
	if (strncmp(gw, "http://", 7) != 0) {
		/* No gateway: the instance's settings.enableGoogleMlIntegration
		 * is off. Google's troubleshooting table's answer (#2454). */
		snprintf(err, errlen, "Failed to connect to remote host: Connection refused.");
		return -1;
	}
	const char *hostport = gw + 7;
	const char *slash = strchr(hostport, '/');
	size_t hl = slash ? (size_t)(slash - hostport) : strlen(hostport);
	char host[256], port[16] = "80";
	if (hl == 0 || hl >= sizeof(host)) {
		snprintf(err, errlen, "Failed to connect to remote host: bad gateway address.");
		return -1;
	}
	memcpy(host, hostport, hl);
	host[hl] = 0;
	char hosthdr[256];
	memcpy(hosthdr, host, hl + 1);
	char *colon = strrchr(host, ':');
	if (colon) {
		*colon = 0;
		snprintf(port, sizeof(port), "%s", colon + 1);
	}
	const char *prefix = slash ? slash : "";

	struct addrinfo hints, *res = NULL, *ai;
	memset(&hints, 0, sizeof(hints));
	hints.ai_family = AF_UNSPEC;
	hints.ai_socktype = SOCK_STREAM;
	int rc = getaddrinfo(host, port, &hints, &res);
	if (rc != 0) {
		snprintf(err, errlen, "Failed to connect to remote host: %s.", gai_strerror(rc));
		return -1;
	}
	int fd = -1;
	for (ai = res; ai; ai = ai->ai_next) {
		fd = socket(ai->ai_family, ai->ai_socktype, ai->ai_protocol);
		if (fd < 0)
			continue;
		struct timeval tv = {CLOUDSQL_ML_TIMEOUT_S, 0};
		setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));
		setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof(tv));
		if (connect(fd, ai->ai_addr, ai->ai_addrlen) == 0)
			break;
		close(fd);
		fd = -1;
	}
	freeaddrinfo(res);
	if (fd < 0) {
		snprintf(err, errlen, "Failed to connect to remote host: %s.", strerror(errno));
		return -1;
	}
	sbuf req = {0};
	char clen[32];
	snprintf(clen, sizeof(clen), "%zu", blen);
	if (sb_str(&req, "POST ") || sb_str(&req, prefix) || sb_str(&req, path) || sb_str(&req, "?") || sb_str(&req, query) ||
	    sb_str(&req, " HTTP/1.0\r\nHost: ") || sb_str(&req, hosthdr) ||
	    sb_str(&req, "\r\nContent-Type: application/octet-stream\r\nContent-Length: ") || sb_str(&req, clen) ||
	    sb_str(&req, "\r\nConnection: close\r\n\r\n") || sb_add(&req, body, blen)) {
		free(req.buf);
		close(fd);
		snprintf(err, errlen, "out of memory");
		return -1;
	}
	size_t off = 0;
	while (off < req.len) {
		ssize_t n = send(fd, req.buf + off, req.len - off, MSG_NOSIGNAL);
		if (n < 0 && errno == EINTR)
			continue;
		if (n <= 0) {
			free(req.buf);
			close(fd);
			snprintf(err, errlen, "Failed to send the request to the model gateway: %s.", strerror(errno));
			return -1;
		}
		off += (size_t)n;
	}
	free(req.buf);
	sbuf raw = {0};
	char chunk[16384];
	for (;;) {
		ssize_t n = recv(fd, chunk, sizeof(chunk), 0);
		if (n < 0 && errno == EINTR)
			continue;
		if (n < 0) {
			free(raw.buf);
			close(fd);
			snprintf(err, errlen, "Failed to read the model's response: %s.", strerror(errno));
			return -1;
		}
		if (n == 0)
			break;
		if (raw.len + (size_t)n > CLOUDSQL_ML_MAX_REPLY || sb_add(&raw, chunk, (size_t)n)) {
			free(raw.buf);
			close(fd);
			snprintf(err, errlen, "Resource exhausted: the model's response is too large.");
			return -1;
		}
	}
	close(fd);
	char *hdrend = raw.buf ? strstr(raw.buf, "\r\n\r\n") : NULL;
	if (!hdrend || strncmp(raw.buf, "HTTP/1.", 7) != 0 || raw.len < 12) {
		free(raw.buf);
		snprintf(err, errlen, "Failed to read the model's response: malformed reply from the model gateway.");
		return -1;
	}
	*status = atoi(raw.buf + 9);
	size_t start = (size_t)(hdrend + 4 - raw.buf);
	reply->buf = NULL;
	reply->len = reply->cap = 0;
	if (sb_add(reply, raw.buf + start, raw.len - start)) {
		free(raw.buf);
		snprintf(err, errlen, "out of memory");
		return -1;
	}
	free(raw.buf);
	return 0;
}

/* cloudsql_ml_call(function, model, payload): the model's answer, as the
 * gateway gives it for function (ml_embedding: the vector's float32
 * values, little-endian; ml_predict_row: the response's JSON). */
bool cloudsql_ml_call_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 3) {
		snprintf(message, 512, "cloudsql_ml_call takes the function, the model and the payload");
		return 1;
	}
	for (unsigned int i = 0; i < 3; i++)
		args->arg_type[i] = STRING_RESULT;
	initid->maybe_null = 1;
	initid->max_length = 16777215UL;
	initid->const_item = 0;
	initid->ptr = NULL;
	return 0;
}

void cloudsql_ml_call_deinit(UDF_INIT *initid) {
	free(initid->ptr);
	initid->ptr = NULL;
}

char *cloudsql_ml_call(UDF_INIT *initid, UDF_ARGS *args, char *result, unsigned long *length, unsigned char *is_null,
                       unsigned char *error) {
	(void)result;
	free(initid->ptr);
	initid->ptr = NULL;
	if (!args->args[0] || !args->args[1] || !args->args[2]) {
		*is_null = 1;
		return NULL;
	}
	sbuf q = {0};
	if (sb_query(&q, "server", env("CLOUDSQL_ML_SERVER"), strlen(env("CLOUDSQL_ML_SERVER"))) ||
	    sb_query(&q, "project", env("CLOUDSQL_ML_PROJECT"), strlen(env("CLOUDSQL_ML_PROJECT"))) ||
	    sb_query(&q, "region", env("CLOUDSQL_ML_REGION"), strlen(env("CLOUDSQL_ML_REGION"))) ||
	    sb_query(&q, "function", args->args[0], args->lengths[0]) || sb_query(&q, "model", args->args[1], args->lengths[1])) {
		free(q.buf);
		fail("out of memory", error);
		return NULL;
	}
	int status = 0;
	sbuf reply = {0};
	char err[512];
	int rc = post("/mysql", q.buf, args->args[2], args->lengths[2], &status, &reply, err, sizeof(err));
	free(q.buf);
	if (rc != 0) {
		fail(err, error);
		return NULL;
	}
	if (status != 200) {
		char msg[512];
		snprintf(msg, sizeof(msg), "%.*s", (int)(reply.len < sizeof(msg) - 1 ? reply.len : sizeof(msg) - 1), reply.buf ? reply.buf : "");
		size_t ml = strlen(msg);
		while (ml && (msg[ml - 1] == '\n' || msg[ml - 1] == '\r'))
			msg[--ml] = 0;
		free(reply.buf);
		fail(ml ? msg : "the model call failed", error);
		return NULL;
	}
	if (!reply.buf) {
		*length = 0;
		return (char *)"";
	}
	initid->ptr = reply.buf;
	*length = reply.len;
	return reply.buf;
}
