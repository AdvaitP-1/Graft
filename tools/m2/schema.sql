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
CREATE TABLE public.accounts (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    external_id uuid NOT NULL,
    balance numeric(12,2) NOT NULL,
    opened date,
    updated timestamptz,
    details jsonb,
    tags text[],
    active boolean,
    UNIQUE (id, external_id)
);
CREATE TABLE public.payments (
    id serial PRIMARY KEY,
    account_id bigint NOT NULL,
    ref uuid NOT NULL,
    FOREIGN KEY (account_id, ref) REFERENCES public.accounts(id, external_id)
);
