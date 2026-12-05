CREATE FUNCTION IF NOT EXISTS string_to_vector RETURNS STRING SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS vector_to_string RETURNS STRING SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS vector_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS cosine_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS dot_product RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS l2_squared_distance RETURNS REAL SONAME 'cloudsql_vector.so';
CREATE FUNCTION IF NOT EXISTS approx_distance RETURNS REAL SONAME 'cloudsql_vector.so';
