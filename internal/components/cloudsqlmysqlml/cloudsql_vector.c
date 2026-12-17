/*
 * Cloud SQL for MySQL's vector search (#2453): the loadable functions
 * string_to_vector, vector_to_string, vector_distance, cosine_distance,
 * dot_product, l2_squared_distance and approx_distance, as
 * docs.cloud.google.com/sql/docs/mysql/functions, work-with-vectors and
 * search-filter-vector-embeddings give them (read 2026-12-03). A vector is
 * stored as Cloud SQL 8.0/8.4 stores it, in a VARBINARY column: one
 * float32 per dimension (4 bytes each, little-endian).
 *
 * Written for CloudBurrow (Apache-2.0). It includes no MySQL header: the
 * loadable function interface's two structures are declared here from
 * MySQL's documented ABI ("Adding a Loadable Function", MySQL 8.0/8.4
 * reference manual), as cloudsql_ml.c declares them, so nothing of
 * MySQL's GPL sources is copied.
 */
#include <ctype.h>
#include <math.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <strings.h>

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

/* mysqld's my_message, as cloudsql_ml.c uses it: the statement fails with
 * str as its message. Weak, so the library loads where it is absent. */
extern void cloudsql_vec_message(unsigned int my_err, const char *str, int my_flags) __asm__("_Z10my_messagejPKci")
    __attribute__((weak));

/* ER_WRONG_ARGUMENTS: "Incorrect arguments to %s". */
#define VEC_ERRNO 1210
/* Cloud SQL 8.0/8.4: "restricted to 16,000 dimensions"; 9.7 (#3027): "restricted
 * to 16,383 dimensions", MySQL's own VECTOR limit, which the build passes. */
#ifndef VEC_MAX_DIMS
#define VEC_MAX_DIMS 16000
#endif
#define VEC_ERRMSG 512

static void vec_fail(const char *msg, unsigned char *error) {
	if (cloudsql_vec_message)
		cloudsql_vec_message(VEC_ERRNO, msg, 0);
	*error = 1;
}

/* A vector's dimensions are its bytes over 4; -1 when it is not a whole
 * number of float32 values or has too many. */
static long vec_dims(unsigned long n) {
	if (n % 4 != 0 || n / 4 > VEC_MAX_DIMS)
		return -1;
	return (long)(n / 4);
}

static float vec_at(const char *p, long i) {
	const unsigned char *b = (const unsigned char *)p + 4 * i;
	uint32_t u = (uint32_t)b[0] | (uint32_t)b[1] << 8 | (uint32_t)b[2] << 16 | (uint32_t)b[3] << 24;
	float f;
	memcpy(&f, &u, 4);
	return f;
}

static void vec_put(char *p, long i, float f) {
	uint32_t u;
	memcpy(&u, &f, 4);
	unsigned char *b = (unsigned char *)p + 4 * i;
	b[0] = u & 0xff;
	b[1] = (u >> 8) & 0xff;
	b[2] = (u >> 16) & 0xff;
	b[3] = (u >> 24) & 0xff;
}

static bool all_strings(UDF_ARGS *args, unsigned int from, unsigned int to) {
	for (unsigned int i = from; i < to && i < args->arg_count; i++)
		args->arg_type[i] = STRING_RESULT;
	return true;
}

/* ---- string_to_vector(string) ---- */

bool string_to_vector_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 1) {
		snprintf(message, VEC_ERRMSG, "string_to_vector takes one argument");
		return true;
	}
	all_strings(args, 0, 1);
	initid->maybe_null = true;
	initid->max_length = 4 * VEC_MAX_DIMS;
	initid->ptr = malloc(4 * VEC_MAX_DIMS);
	if (!initid->ptr) {
		snprintf(message, VEC_ERRMSG, "string_to_vector: out of memory");
		return true;
	}
	return false;
}

void string_to_vector_deinit(UDF_INIT *initid) { free(initid->ptr); }

char *string_to_vector(UDF_INIT *initid, UDF_ARGS *args, char *result, unsigned long *length, unsigned char *is_null,
		       unsigned char *error) {
	(void)result;
	const char *s = args->args[0];
	/* An empty string is NULL: mysqld evaluates the function once while
	 * it prepares a statement whose argument is a parameter, with the
	 * parameter not yet bound and empty. */
	if (!s || args->lengths[0] == 0) {
		*is_null = 1;
		return NULL;
	}
	unsigned long n = args->lengths[0], i = 0;
	char num[64];
	long d = 0;
	while (i < n && isspace((unsigned char)s[i]))
		i++;
	if (i >= n || s[i] != '[')
		goto bad;
	i++;
	while (i < n && isspace((unsigned char)s[i]))
		i++;
	if (i < n && s[i] == ']') {
		i++;
		goto end;
	}
	for (;;) {
		while (i < n && isspace((unsigned char)s[i]))
			i++;
		unsigned long st = i;
		while (i < n && s[i] != ',' && s[i] != ']' && !isspace((unsigned char)s[i]))
			i++;
		if (i == st || i - st >= sizeof num)
			goto bad;
		memcpy(num, s + st, i - st);
		num[i - st] = 0;
		char *e;
		float f = strtof(num, &e);
		if (*e != 0 || !isfinite(f))
			goto bad;
		if (d >= VEC_MAX_DIMS) {
			vec_fail("string_to_vector: a vector has at most 16000 dimensions", error);
			return NULL;
		}
		vec_put(initid->ptr, d++, f);
		while (i < n && isspace((unsigned char)s[i]))
			i++;
		if (i < n && s[i] == ',') {
			i++;
			continue;
		}
		if (i < n && s[i] == ']') {
			i++;
			break;
		}
		goto bad;
	}
end:
	while (i < n && isspace((unsigned char)s[i]))
		i++;
	if (i != n || d == 0)
		goto bad;
	*length = 4 * d;
	return initid->ptr;
bad:
	vec_fail("string_to_vector: the argument is not a vector of the form '[1,2,3]'", error);
	return NULL;
}

/* ---- vector_to_string(vector) ---- */

bool vector_to_string_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 1) {
		snprintf(message, VEC_ERRMSG, "vector_to_string takes one argument");
		return true;
	}
	all_strings(args, 0, 1);
	initid->maybe_null = true;
	initid->max_length = 2 + 17 * VEC_MAX_DIMS;
	initid->ptr = malloc(initid->max_length + 1);
	if (!initid->ptr) {
		snprintf(message, VEC_ERRMSG, "vector_to_string: out of memory");
		return true;
	}
	return false;
}

void vector_to_string_deinit(UDF_INIT *initid) { free(initid->ptr); }

/* fmt_float writes f's shortest decimal form that reads back as f. */
static int fmt_float(char *out, size_t cap, float f) {
	for (int p = 1; p <= 9; p++) {
		int w = snprintf(out, cap, "%.*g", p, (double)f);
		if (strtof(out, NULL) == f)
			return w;
	}
	return snprintf(out, cap, "%.9g", (double)f);
}

char *vector_to_string(UDF_INIT *initid, UDF_ARGS *args, char *result, unsigned long *length, unsigned char *is_null,
		       unsigned char *error) {
	(void)result;
	if (!args->args[0]) {
		*is_null = 1;
		return NULL;
	}
	long d = vec_dims(args->lengths[0]);
	if (d <= 0) {
		vec_fail("vector_to_string: the argument is not a vector", error);
		return NULL;
	}
	char *o = initid->ptr;
	size_t w = 0;
	o[w++] = '[';
	for (long i = 0; i < d; i++) {
		if (i)
			o[w++] = ',';
		w += (size_t)fmt_float(o + w, 17, vec_at(args->args[0], i));
	}
	o[w++] = ']';
	*length = w;
	return o;
}

/* ---- distances ---- */

enum measure { M_NONE = 0, M_L2 = 1, M_COSINE, M_DOT };

/* parse_measure reads the distance_measure (and num_leaves_to_search)
 * of an options string such as 'distance_measure=cosine,num_leaves_to_search=10'.
 * It returns M_NONE when the option is absent and -1 when the string is
 * not valid. */
static int parse_measure(const char *s, unsigned long n, bool approx) {
	int m = M_NONE;
	char buf[256];
	if (n >= sizeof buf)
		return -1;
	memcpy(buf, s, n);
	buf[n] = 0;
	char *save = NULL;
	for (char *tok = strtok_r(buf, ",", &save); tok; tok = strtok_r(NULL, ",", &save)) {
		char *eq = strchr(tok, '=');
		if (!eq)
			return -1;
		*eq = 0;
		char *k = tok, *v = eq + 1;
		while (isspace((unsigned char)*k))
			k++;
		for (char *e = k + strlen(k); e > k && isspace((unsigned char)e[-1]); e--)
			e[-1] = 0;
		while (isspace((unsigned char)*v))
			v++;
		for (char *e = v + strlen(v); e > v && isspace((unsigned char)e[-1]); e--)
			e[-1] = 0;
		if (strcasecmp(k, "distance_measure") == 0) {
			if (strcasecmp(v, "l2_squared") == 0 || strcasecmp(v, "l2_squared_distance") == 0)
				m = M_L2;
			else if (strcasecmp(v, "cosine") == 0 || strcasecmp(v, "cosine_distance") == 0)
				m = M_COSINE;
			else if (strcasecmp(v, "dot_product") == 0)
				m = M_DOT;
			else
				return -1;
		} else if (approx && strcasecmp(k, "num_leaves_to_search") == 0) {
			char *e;
			long l = strtol(v, &e, 10);
			if (*v == 0 || *e != 0 || l < 1)
				return -1;
		} else {
			return -1;
		}
	}
	return m;
}

static bool dist_init(UDF_INIT *initid, UDF_ARGS *args, char *message, const char *name, unsigned int min,
		      unsigned int max) {
	if (args->arg_count < min || args->arg_count > max) {
		if (min == max)
			snprintf(message, VEC_ERRMSG, "%s takes %u arguments", name, min);
		else
			snprintf(message, VEC_ERRMSG, "%s takes %u or %u arguments", name, min, max);
		return true;
	}
	all_strings(args, 0, args->arg_count);
	initid->maybe_null = true;
	initid->decimals = 31;
	return false;
}

/* distance computes measure m between args 0 and 1. */
static double distance(const char *name, UDF_ARGS *args, int m, unsigned char *is_null, unsigned char *error) {
	char msg[VEC_ERRMSG];
	if (!args->args[0] || !args->args[1]) {
		*is_null = 1;
		return 0;
	}
	long a = vec_dims(args->lengths[0]), b = vec_dims(args->lengths[1]);
	if (a <= 0 || b <= 0) {
		snprintf(msg, sizeof msg, "%s: an argument is not a vector", name);
		vec_fail(msg, error);
		return 0;
	}
	if (a != b) {
		snprintf(msg, sizeof msg, "%s: the vectors have different dimensions (%ld and %ld)", name, a, b);
		vec_fail(msg, error);
		return 0;
	}
	double dot = 0, na = 0, nb = 0, l2 = 0;
	for (long i = 0; i < a; i++) {
		double x = vec_at(args->args[0], i), y = vec_at(args->args[1], i);
		dot += x * y;
		na += x * x;
		nb += y * y;
		l2 += (x - y) * (x - y);
	}
	switch (m) {
	case M_COSINE:
		if (na == 0 || nb == 0) {
			*is_null = 1;
			return 0;
		}
		return 1 - dot / (sqrt(na) * sqrt(nb));
	case M_DOT:
		return dot;
	default:
		return l2;
	}
}

bool cosine_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "cosine_distance", 2, 2); }
double cosine_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	return distance("cosine_distance", a, M_COSINE, is_null, error);
}

bool dot_product_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "dot_product", 2, 2); }
double dot_product(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	return distance("dot_product", a, M_DOT, is_null, error);
}

bool l2_squared_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) {
	return dist_init(i, a, m, "l2_squared_distance", 2, 2);
}
double l2_squared_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	return distance("l2_squared_distance", a, M_L2, is_null, error);
}

/* vector_distance(v1, v2[, 'distance_measure=...']): l2_squared by default. */
bool vector_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "vector_distance", 2, 3); }
double vector_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	int m = M_L2;
	if (a->arg_count == 3 && a->args[2]) {
		m = parse_measure(a->args[2], a->lengths[2], false);
		if (m < 0) {
			vec_fail("vector_distance: the options are not valid; distance_measure is one of l2_squared, cosine and dot_product",
				 error);
			return 0;
		}
		if (m == M_NONE)
			m = M_L2;
	}
	return distance("vector_distance", a, m, is_null, error);
}

/* approx_distance(column, query, 'distance_measure=...[,num_leaves_to_search=N]'):
 * distance_measure is required. CloudBurrow serves it as an exact scan,
 * the search Cloud SQL itself falls back to without a vector index; the
 * dot product's distance is its negation, so that the nearest rows sort
 * first. */
bool approx_distance_init(UDF_INIT *i, UDF_ARGS *a, char *m) { return dist_init(i, a, m, "approx_distance", 3, 3); }
double approx_distance(UDF_INIT *i, UDF_ARGS *a, unsigned char *is_null, unsigned char *error) {
	(void)i;
	int m = a->args[2] ? parse_measure(a->args[2], a->lengths[2], true) : M_NONE;
	if (m <= 0) {
		vec_fail("approx_distance: the options need distance_measure, one of l2_squared, cosine and dot_product", error);
		return 0;
	}
	double d = distance("approx_distance", a, m, is_null, error);
	return m == M_DOT ? -d : d;
}

/*
 * #2463: the vector indexes' counters, kept in mysqld's memory so that
 * they start at 0 at each server start, as Cloud SQL's do ("Number of ANN
 * queries on this index since server start",
 * docs.cloud.google.com/sql/docs/mysql/information-schema, read
 * 2026-12-03):
 *
 *   cloudsql_vector_counter(kind, key, delta) adds delta to the counter
 *   kind ('q' ANN queries, 'm' mutations, 'f' KNN fallbacks; 'r' resets
 *   key's) of key (db.table) and returns it.
 *
 * #2463: which indexes are "opened in the memory after restart"
 * (create-manage-vector-indexes, read 2026-12-12: innodb_vector_indexes
 * "lists all the vector indexes that are opened in the memory after
 * restart", innodb_all_vector_indexes those that exist "even if they
 * aren't opened in the memory yet", and "inactive indexes are unloaded to
 * make room for other requests"):
 *
 *   'l' with delta 0 returns 1 when key's index is open, 0 otherwise;
 *   'l' with delta > 0 opens it, delta being its TREE_MEMORY, and then
 *   unloads the least recently used other open indexes while the open
 *   indexes' memory is above cloudsql_vector_max_mem_size;
 *   'l' with delta < 0 closes it (a renamed index that was not open);
 *   'x' sets that limit (delta) and returns the previous one.
 *
 * An index opens when it is built, searched (ANN) or changed (a
 * mutation), and every open index closes when mysqld stops.
 *
 * The KNN fallbacks are also the status variable
 * Cloudsql_vector_knn_fallback ("SHOW global status LIKE
 * '%cloudsql_vector_knn_fallback%'"), which the library serves as a
 * daemon plugin (mysqld --plugin-load-add=cloudsql_vector.so). The
 * plugin's structures are declared here from the reference manual's
 * "Plugin Data Structures" and "Server Plugin Status and System
 * Variables" (MySQL 8.0/8.4), as the loadable function's are above.
 */
#include <pthread.h>

#define VEC_KEYS 4096
#define VEC_KEYLEN 130

struct vec_counter {
	char key[VEC_KEYLEN];
	long long queries, mutations;
	int loaded;
	long long tree_mem;
	unsigned long long used;
};

static pthread_mutex_t vec_mu = PTHREAD_MUTEX_INITIALIZER;
static struct vec_counter vec_counters[VEC_KEYS];
static long long vec_knn_fallback;
static long long vec_max_mem;
static unsigned long long vec_tick;

/* vec_evict unloads the least recently used open indexes other than keep
 * while the open indexes' memory is above vec_max_mem. vec_mu is held. */
static void vec_evict(struct vec_counter *keep) {
	if (vec_max_mem <= 0)
		return;
	for (;;) {
		long long total = 0;
		struct vec_counter *lru = NULL;
		for (int i = 0; i < VEC_KEYS; i++) {
			struct vec_counter *c = &vec_counters[i];
			if (c->key[0] == 0 || !c->loaded)
				continue;
			total += c->tree_mem;
			if (c != keep && (!lru || c->used < lru->used))
				lru = c;
		}
		if (total <= vec_max_mem || !lru)
			return;
		lru->loaded = 0;
	}
}

static long long vec_count(char kind, const char *key, unsigned long n, long long delta) {
	long long v = 0;
	pthread_mutex_lock(&vec_mu);
	if (kind == 'f') {
		vec_knn_fallback += delta;
		v = vec_knn_fallback;
		pthread_mutex_unlock(&vec_mu);
		return v;
	}
	if (kind == 'x') {
		v = vec_max_mem;
		vec_max_mem = delta;
		pthread_mutex_unlock(&vec_mu);
		return v;
	}
	if (n >= VEC_KEYLEN)
		n = VEC_KEYLEN - 1;
	struct vec_counter *c = NULL, *empty = NULL;
	for (int i = 0; i < VEC_KEYS; i++) {
		if (vec_counters[i].key[0] == 0) {
			if (!empty)
				empty = &vec_counters[i];
			continue;
		}
		if (strlen(vec_counters[i].key) == n && memcmp(vec_counters[i].key, key, n) == 0) {
			c = &vec_counters[i];
			break;
		}
	}
	if (!c && delta != 0 && kind != 'r' && empty) {
		c = empty;
		memcpy(c->key, key, n);
		c->key[n] = 0;
	}
	if (c) {
		switch (kind) {
		case 'q':
			v = c->queries += delta;
			if (delta > 0)
				c->used = ++vec_tick;
			break;
		case 'm':
			v = c->mutations += delta;
			if (delta > 0 && !c->loaded) {
				c->loaded = 1;
				c->used = ++vec_tick;
				vec_evict(c);
			}
			break;
		case 'l':
			if (delta > 0) {
				c->loaded = 1;
				c->tree_mem = delta;
				c->used = ++vec_tick;
				vec_evict(c);
			} else if (delta < 0)
				c->loaded = 0;
			v = c->loaded;
			break;
		case 'r':
			c->key[0] = 0;
			c->queries = c->mutations = 0;
			c->loaded = 0;
			c->tree_mem = 0;
			c->used = 0;
			break;
		}
	}
	pthread_mutex_unlock(&vec_mu);
	return v;
}

bool cloudsql_vector_counter_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 3) {
		snprintf(message, VEC_ERRMSG, "cloudsql_vector_counter takes 3 arguments");
		return true;
	}
	args->arg_type[0] = STRING_RESULT;
	args->arg_type[1] = STRING_RESULT;
	args->arg_type[2] = INT_RESULT;
	initid->maybe_null = false;
	initid->const_item = false;
	return false;
}

long long cloudsql_vector_counter(UDF_INIT *initid, UDF_ARGS *args, unsigned char *is_null, unsigned char *error) {
	(void)initid;
	(void)is_null;
	(void)error;
	if (!args->args[0] || args->lengths[0] < 1 || !args->args[1])
		return 0;
	long long delta = args->args[2] ? *(long long *)args->args[2] : 0;
	return vec_count(args->args[0][0], args->args[1], args->lengths[1], delta);
}

/* #2469: the KNN fallback's warning, which Cloud SQL "push[es] to the
 * client indicating that exact search was performed and the reason why"
 * (search-filter-vector-embeddings, read 2026-12-03; its code and wording
 * are not documented, so both are CloudBurrow's:
 * UNVERIFIED, re-read 2026-12-03). mysqld's
 * push_warning(THD *, Sql_condition::enum_severity_level, uint, const
 * char *) and thd_get_current_thd(), which mysqld 8.0 exports, are
 * declared from their ABI as my_message is above (SL_WARNING is 1): the
 * warning is the statement's own, so SHOW WARNINGS and the OK/EOF
 * packet's warning count show it. Weak, so the library loads where they
 * are absent, and then pushes nothing. */
#define VEC_WARN_CODE 1105
extern void *cloudsql_vec_current_thd(void) __asm__("_Z19thd_get_current_thdv") __attribute__((weak));
extern void cloudsql_vec_push_warning(void *thd, int level, unsigned int code, const char *msg) __asm__(
    "_Z12push_warningP3THDN13Sql_condition19enum_severity_levelEjPKc") __attribute__((weak));

static void vec_warn(const char *why, unsigned long n) {
	if (!cloudsql_vec_current_thd || !cloudsql_vec_push_warning)
		return;
	void *thd = cloudsql_vec_current_thd();
	if (!thd)
		return;
	char msg[VEC_ERRMSG];
	if (n > 256)
		n = 256;
	snprintf(msg, sizeof msg, "Exact (KNN) search was performed instead of an ANN search: %.*s", (int)n, why);
	cloudsql_vec_push_warning(thd, 1, VEC_WARN_CODE, msg);
}

/* cloudsql_vector_note(decision[, warn]) counts mysql.cloudsql_vector_search's
 * decision once per statement execution, at its first row ('q' and the
 * index's db.table for an ANN search, 'f' and the reason for a KNN
 * fallback), and returns 0; the connector calls it in the statement. With
 * warn set (the connector sets it in every statement, a data change's
 * too, #2474: code 1105 is not one a strict sql_mode raises to an error),
 * a fallback also pushes its warning (#2469). */
bool cloudsql_vector_note_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 1 && args->arg_count != 2) {
		snprintf(message, VEC_ERRMSG, "cloudsql_vector_note takes 1 or 2 arguments");
		return true;
	}
	args->arg_type[0] = STRING_RESULT;
	if (args->arg_count == 2)
		args->arg_type[1] = INT_RESULT;
	initid->ptr = calloc(1, 1);
	if (!initid->ptr) {
		snprintf(message, VEC_ERRMSG, "cloudsql_vector_note: out of memory");
		return true;
	}
	initid->maybe_null = false;
	initid->const_item = false;
	return false;
}

void cloudsql_vector_note_deinit(UDF_INIT *initid) { free(initid->ptr); }

long long cloudsql_vector_note(UDF_INIT *initid, UDF_ARGS *args, unsigned char *is_null, unsigned char *error) {
	(void)is_null;
	(void)error;
	if (initid->ptr[0] || !args->args[0] || args->lengths[0] < 1)
		return 0;
	initid->ptr[0] = 1;
	if (args->args[0][0] == 'q')
		vec_count('q', args->args[0] + 1, args->lengths[0] - 1, 1);
	else if (args->args[0][0] == 'f') {
		vec_count('f', "", 0, 1);
		if (args->arg_count == 2 && args->args[1] && *(long long *)args->args[1] != 0)
			vec_warn(args->args[0] + 1, args->lengths[0] - 1);
	}
	return 0;
}

/* cloudsql_vector_first() returns 1 the first time it is evaluated in a
 * statement execution and 0 afterwards (#2540). The connector puts it
 * before cloudsql_vector_note in an AND, which mysqld evaluates left to
 * right and stops at the first false operand (Item_cond_and::val_int), so
 * the decision's stored function, which reads information_schema, runs
 * once per execution rather than for every row the block reads (and for
 * every outer row of a correlated subquery). Its state lives in initid,
 * as cloudsql_vector_note's does, so both reset together; the decision
 * cannot change within one execution. */
bool cloudsql_vector_first_init(UDF_INIT *initid, UDF_ARGS *args, char *message) {
	if (args->arg_count != 0) {
		snprintf(message, VEC_ERRMSG, "cloudsql_vector_first takes no arguments");
		return true;
	}
	initid->ptr = calloc(1, 1);
	if (!initid->ptr) {
		snprintf(message, VEC_ERRMSG, "cloudsql_vector_first: out of memory");
		return true;
	}
	initid->maybe_null = false;
	initid->const_item = false;
	return false;
}

void cloudsql_vector_first_deinit(UDF_INIT *initid) { free(initid->ptr); }

long long cloudsql_vector_first(UDF_INIT *initid, UDF_ARGS *args, unsigned char *is_null, unsigned char *error) {
	(void)args;
	(void)is_null;
	(void)error;
	if (initid->ptr[0])
		return 0;
	initid->ptr[0] = 1;
	return 1;
}

/* The daemon plugin: MYSQL_DAEMON_PLUGIN, whose descriptor and status
 * variables are as the manual gives them. */
enum vec_show_type { VEC_SHOW_UNDEF, VEC_SHOW_BOOL, VEC_SHOW_INT, VEC_SHOW_LONG, VEC_SHOW_LONGLONG };
enum vec_show_scope { VEC_SHOW_SCOPE_UNDEF, VEC_SHOW_SCOPE_GLOBAL };

struct vec_show_var {
	const char *name;
	char *value;
	enum vec_show_type type;
	enum vec_show_scope scope;
};

struct vec_daemon {
	int interface_version;
};

struct vec_plugin {
	int type;
	void *info;
	const char *name;
	const char *author;
	const char *descr;
	int license;
	int (*init)(void *);
	int (*check_uninstall)(void *);
	int (*deinit)(void *);
	unsigned int version;
	struct vec_show_var *status_vars;
	void **system_vars;
	void *reserved1;
	unsigned long flags;
};

/* MYSQL_DAEMON_INTERFACE_VERSION is the server's MYSQL_VERSION_ID << 8,
 * which mysqld requires exactly: the image's build passes it. */
#ifndef VEC_MYSQL_VERSION_ID
#define VEC_MYSQL_VERSION_ID 0
#endif
static struct vec_daemon vec_daemon_info = {VEC_MYSQL_VERSION_ID << 8};
/* #2464: the session variables cloudsql_vector_iterative_filtering
 * ("SET SESSION cloudsql_vector_iterative_filtering=on"; "turned off for
 * all sessions") and cloudsql_vector_iterative_filtering_max_neighbors
 * ("SET cloudsql_vector_iterative_filtering_max_neighbors=600"; default
 * 500, minimum 10, maximum 1000), as search-filter-vector-embeddings
 * gives them (read 2026-12-05). The plugin is named cloudsql_vector, so
 * mysqld names them cloudsql_vector_<name>; the instance's flags are
 * their global values (--cloudsql-vector-iterative-filtering...). These
 * are MYSQL_THDVAR_BOOL and MYSQL_THDVAR_LONG as the manual's "Server
 * Plugin Status and System Variables" gives them: the header, the
 * session offset (-1 until mysqld sets it), the default, for a long its
 * bounds and block size, and the resolver mysqld fills in. A NULL check
 * or update is mysqld's own for the type. Search is exact (every leaf),
 * so a filtered search returns every match up to LIMIT whatever they
 * are. */
#define VEC_PLUGIN_VAR_BOOL 0x0001
#define VEC_PLUGIN_VAR_LONG 0x0003
#define VEC_PLUGIN_VAR_THDLOCAL 0x0100
#define VEC_PLUGIN_VAR_HEADER \
	int flags;            \
	const char *name;     \
	const char *comment;  \
	void *check;          \
	void *update

static struct {
	VEC_PLUGIN_VAR_HEADER;
	int offset;
	const _Bool def_val;
	_Bool *(*resolve)(void *thd, int offset);
} vec_sysvar_iterative = {VEC_PLUGIN_VAR_BOOL | VEC_PLUGIN_VAR_THDLOCAL, "iterative_filtering",
			  "Fetch more neighbors from the vector index until the LIMIT is found", NULL, NULL, -1, 0, NULL};

static struct {
	VEC_PLUGIN_VAR_HEADER;
	int offset;
	long def_val, min_val, max_val, blk_sz;
	long *(*resolve)(void *thd, int offset);
} vec_sysvar_max_neighbors = {VEC_PLUGIN_VAR_LONG | VEC_PLUGIN_VAR_THDLOCAL, "iterative_filtering_max_neighbors",
			      "The most neighbors iterative filtering requests", NULL, NULL, -1, 500, 10, 1000, 0, NULL};

static void *vec_sysvars[] = {&vec_sysvar_iterative, &vec_sysvar_max_neighbors, NULL};

static struct vec_show_var vec_status[] = {
    {"Cloudsql_vector_knn_fallback", (char *)&vec_knn_fallback, VEC_SHOW_LONGLONG, VEC_SHOW_SCOPE_GLOBAL},
    {0, 0, VEC_SHOW_UNDEF, VEC_SHOW_SCOPE_UNDEF},
};

/* MYSQL_PLUGIN_INTERFACE_VERSION of 8.0 and 8.4; MYSQL_DAEMON_PLUGIN;
 * PLUGIN_LICENSE_PROPRIETARY (0) is "not GPL", Apache-2.0 here. */
int _mysql_plugin_interface_version_ = 0x010B;
int _mysql_sizeof_struct_st_plugin_ = sizeof(struct vec_plugin);
struct vec_plugin _mysql_plugin_declarations_[] = {
    {3, &vec_daemon_info, "cloudsql_vector", "CloudBurrow", "Cloud SQL for MySQL's vector search counters", 0, NULL, NULL, NULL,
     0x0100, vec_status, vec_sysvars, NULL, 0},
    {0, NULL, NULL, NULL, NULL, 0, NULL, NULL, NULL, 0, NULL, NULL, NULL, 0},
};
