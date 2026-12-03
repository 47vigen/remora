-- A cost alias may pin its token mix as JSON {"in":...,"out":...,"cache":...}; NULL = learned from its own traffic.
-- strategy is free TEXT (0006), so "cost" needs no change there.
ALTER TABLE aliases ADD COLUMN cost_mix TEXT CHECK (cost_mix IS NULL OR json_valid(cost_mix));
