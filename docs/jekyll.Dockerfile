FROM ruby:3.4

WORKDIR /srv/jekyll

COPY Gemfile Gemfile.lock ./

RUN bundle install
