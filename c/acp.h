#ifndef ACP_H
#define ACP_H

#include <stddef.h>

int acp_worker_arg(const char *arg);

int acp_run(const char *exe, const char *const *args, size_t arg_count,
            const char *model, const char *home, const char *name, int auth_missing);

#endif
