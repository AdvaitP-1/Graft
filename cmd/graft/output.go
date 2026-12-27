package main

import (
	"encoding/json"
	"fmt"
	"io"
	"text/tabwriter"

	graft "github.com/AdvaitP-1/Graft/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type result struct {
	Namespace  string       `json:"namespace"`
	Name       string       `json:"name"`
	UID        string       `json:"uid"`
	RequestID  string       `json:"requestId"`
	Template   string       `json:"template"`
	TTL        string       `json:"ttl"`
	Phase      string       `json:"phase"`
	SecretName string       `json:"secretName"`
	Endpoint   string       `json:"endpoint"`
	ExpiresAt  *metav1.Time `json:"expiresAt"`
}

func describe(b *graft.DatabaseBranch) result {
	r := result{
		Namespace: b.Namespace, Name: b.Name, UID: string(b.UID),
		RequestID: b.Annotations[requestKey], Template: b.Spec.TemplateRef, TTL: b.Spec.TTL.Duration.String(),
		Phase: phase(b), ExpiresAt: b.Status.ExpiresAt,
	}
	if r.Phase == "Ready" {
		r.SecretName, r.Endpoint = b.Status.SecretName, b.Status.Endpoint
	}
	return r
}

func (o options) write(w io.Writer, rows []result) error {
	if o.output == "json" {
		if o.command == "list" {
			return json.NewEncoder(w).Encode(rows)
		}
		return json.NewEncoder(w).Encode(rows[0])
	}
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "NAMESPACE\tNAME\tPHASE\tUID\tSECRET\tENDPOINT")
	for _, r := range rows {
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Namespace, r.Name, r.Phase, r.UID, r.SecretName, r.Endpoint)
	}
	return t.Flush()
}
