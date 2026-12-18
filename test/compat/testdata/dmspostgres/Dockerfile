# Database Migration Service's PostgreSQL source and its SSH containers'
# base, and the AlloyDB pooler tests' psql (test/compat's dmsPostgresImage,
# #2257, #2386): Cloud SQL's POSTGRES_15 server image,
# components.CloudSQLPostgres15Image (15.19), unchanged. A prebuilt test
# image (.github/scripts/test-image.sh, #3203) so a compat part loads it
# rather than its Docker pulling it from Docker Hub in a test; test/repo
# holds the pin to the component's.
FROM postgres:15-alpine@sha256:f7d23353e1b15400d22ebe31189f4d314b87a4c129cc400c8c2d8d4ca127bf81
