CREATE TABLE public.customers (
    id integer PRIMARY KEY,
    name text NOT NULL UNIQUE,
    note text,
    region text NOT NULL
);
CREATE TABLE public.preferences (
    customer_id integer PRIMARY KEY REFERENCES public.customers,
    owner_name text NOT NULL REFERENCES public.customers(name)
);
