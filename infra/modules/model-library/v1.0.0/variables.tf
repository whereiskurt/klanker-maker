variable "bucket_name" {
  description = "Model-library bucket name ({prefix}-models-{account}-{region-label}). Empty creates nothing."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Resource tags to merge onto the bucket."
  type        = map(string)
  default     = {}
}
